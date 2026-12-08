package service

import (
	"encoding/json"
	"strconv"
	"sync"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/bwlimit"
	"github.com/alireza0/s-ui/core/devlimit"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"
)

var (
	LastUpdate int64
	corePtr    *core.Core

	// Serialises whole start/stop/restart/maintenance sequences, not just a
	// flag: corePtr.IsRunning() is false for the seconds a start takes.
	// Outer lock; core.Core.mu is the inner one.
	lifecycleMu sync.Mutex

	failMu            sync.Mutex
	lastStartFailTime time.Time
	startCooldown     = 15 * time.Second
)

type ConfigService struct {
	ClientService
	TlsService
	SettingService
	InboundService
	OutboundService
	ServicesService
	EndpointService
}

// SingBoxConfig is the shape GetConfig decodes the stored base config into
// before filling in the objects held in the database. Every top-level sing-box
// key has to be listed here: anything missing is silently dropped on the way
// through, even when the operator wrote it by hand.
type SingBoxConfig struct {
	Schema string          `json:"$schema,omitempty"`
	Log    json.RawMessage `json:"log"`
	Dns    json.RawMessage `json:"dns"`
	Ntp    json.RawMessage `json:"ntp"`
	// Global certificate store settings, and the shared certificate providers
	// referenced by tag from a TLS config's certificate_provider. Providers are
	// edited alongside the TLS configs but stored in the base config.
	Certificate          json.RawMessage   `json:"certificate,omitempty"`
	CertificateProviders []json.RawMessage `json:"certificate_providers,omitempty"`
	// Named HTTP clients, referenced by remote rule-sets and by
	// route.default_http_client.
	HTTPClients       []json.RawMessage `json:"http_clients,omitempty"`
	NetworkNamespaces []json.RawMessage `json:"network_namespaces,omitempty"`
	Inbounds          []json.RawMessage `json:"inbounds"`
	Outbounds         []json.RawMessage `json:"outbounds"`
	Services          []json.RawMessage `json:"services"`
	Endpoints         []json.RawMessage `json:"endpoints"`
	Route             json.RawMessage   `json:"route"`
	Experimental      json.RawMessage   `json:"experimental"`
}

func NewConfigService(core *core.Core) *ConfigService {
	corePtr = core
	return &ConfigService{}
}

func (s *ConfigService) GetConfig(data string) (*[]byte, error) {
	var err error
	if len(data) == 0 {
		data, err = s.SettingService.GetConfig()
		if err != nil {
			return nil, err
		}
	}
	singboxConfig := SingBoxConfig{}
	err = json.Unmarshal([]byte(data), &singboxConfig)
	if err != nil {
		return nil, err
	}

	singboxConfig.Inbounds, err = s.InboundService.GetAllConfig(database.GetDB())
	if err != nil {
		return nil, err
	}
	singboxConfig.Outbounds, err = s.OutboundService.GetAllConfig(database.GetDB())
	if err != nil {
		return nil, err
	}
	singboxConfig.Services, err = s.ServicesService.GetAllConfig(database.GetDB())
	if err != nil {
		return nil, err
	}
	singboxConfig.Endpoints, err = s.EndpointService.GetAllConfig(database.GetDB())
	if err != nil {
		return nil, err
	}
	if err = ensureDefaultHTTPClient(&singboxConfig); err != nil {
		return nil, err
	}
	// Refresh the in-memory per-user device limits so the core's connection
	// path sees the latest values without a DB hit on every connection.
	devlimit.Reload(s.loadDeviceLimits())
	// Same for the bandwidth caps a client's group stands for.
	bwlimit.Reload(s.loadGroupLimits())
	rawConfig, err := json.MarshalIndent(singboxConfig, "", "  ")
	if err != nil {
		return nil, err
	}
	return &rawConfig, nil
}

// loadDeviceLimits reads the per-user device limits from the clients table.
// The limit lives in the `devs` column (0 means "no limit").
// It is read with raw SQL so a deployment that has not added the column still
// builds its config: the query fails, a warning is logged, and every user
// gets no limit.
func (s *ConfigService) loadDeviceLimits() map[string]int {
	type devRow struct {
		Name string
		Devs int
	}
	var rows []devRow
	if err := database.GetDB().Table("clients").Select("name, devs").Scan(&rows).Error; err != nil {
		logger.Warning("devlimit: could not load device limits: ", err)
		return nil
	}
	m := make(map[string]int, len(rows))
	for _, r := range rows {
		m[r.Name] = r.Devs
	}
	return m
}

// loadGroupLimits reads the bandwidth caps that clients' groups stand for.
//
// A group that is set but does not read as a bandwidth is capped at
// bwlimit.DefaultKbit here, exactly the way a save rewrites it, so a row that
// predates the feature or was edited by hand is metered rather than let
// through. The query is raw SQL for the same reason as the device limits: a
// database the panel cannot read a group out of is a warning, not a failed
// config build.
func (s *ConfigService) loadGroupLimits() map[string]bwlimit.Limit {
	db := database.GetDB()
	if db == nil {
		// A config build without a database (tests, early startup) has no
		// groups to read; nothing is capped.
		return nil
	}
	var rows []struct {
		Name  string
		Group string
	}
	// "group" is a keyword, hence the quoting.
	if err := db.Raw(`SELECT name, "group" FROM clients`).Scan(&rows).Error; err != nil {
		logger.Warning("bwlimit: could not load client groups: ", err)
		return nil
	}
	m := make(map[string]bwlimit.Limit, len(rows))
	for _, r := range rows {
		if limit, ok := bwlimit.Group(r.Group); ok {
			m[r.Name] = limit
		}
	}
	return m
}

// ReloadGroupLimits refreshes the caps from the database. The core reads them
// at connection time, so a client edit has to push a fresh table even though a
// client edit does not restart the core.
func (s *ConfigService) ReloadGroupLimits() {
	limits := s.loadGroupLimits()
	bwlimit.Reload(limits)
	// One line per save: this is how an operator confirms from the journal that
	// the caps they set in the panel reached the core.
	logger.Info("bwlimit: ", len(limits), " client(s) capped by group")
}

// ReloadDeviceLimits refreshes the per-user device limits from the database.
// The core reads them at connection time, so a client edit has to push a fresh
// table even though a client edit does not restart the core. Without this a
// devs value changed in the panel would not take effect until the next full
// config rebuild (startup or config restart), and the core would keep applying
// the stale limit (or the default) to new connections.
func (s *ConfigService) ReloadDeviceLimits() {
	limits := s.loadDeviceLimits()
	devlimit.Reload(limits)
	// One line per save: this is how an operator confirms from the journal that
	// the device limits they set in the panel reached the core.
	logger.Info("devlimit: ", len(limits), " client(s) with device limits")
}

// defaultHTTPClientTag names the HTTP client remote rule-sets download over
// when the operator has not set one up.
const defaultHTTPClientTag = "default"

// ensureDefaultHTTPClient declares an HTTP client for remote rule-sets that
// name none. Left implicit, sing-box 1.14 downloads them over the default
// outbound and reports that fallback as deprecated; declaring a client with no
// detour says exactly the same thing. It is added to the generated config
// rather than to the stored one, so it also covers rule-sets added later.
//
// An operator who named a default themselves is left alone; one who only
// declared clients still gets a default, since otherwise the rule-sets that
// name none keep falling back.
func ensureDefaultHTTPClient(config *SingBoxConfig) error {
	if len(config.Route) == 0 {
		return nil
	}
	var route map[string]json.RawMessage
	if err := json.Unmarshal(config.Route, &route); err != nil {
		// A route section the panel cannot read is passed through untouched.
		return nil
	}
	if raw, ok := route["default_http_client"]; ok && !isEmptyRawJSON(raw) {
		return nil
	}
	if !hasImplicitHTTPClientRuleSet(route["rule_set"]) {
		return nil
	}

	tagName := unusedHTTPClientTag(config.HTTPClients)
	client, err := json.Marshal(map[string]string{"tag": tagName})
	if err != nil {
		return err
	}
	tag, err := json.Marshal(tagName)
	if err != nil {
		return err
	}
	route["default_http_client"] = tag
	encodedRoute, err := json.Marshal(route)
	if err != nil {
		return err
	}
	config.HTTPClients = append(config.HTTPClients, client)
	config.Route = encodedRoute
	return nil
}

// unusedHTTPClientTag names the added client without colliding with one the
// operator declared.
func unusedHTTPClientTag(clients []json.RawMessage) string {
	taken := make(map[string]struct{}, len(clients))
	for _, client := range clients {
		var fields struct {
			Tag string `json:"tag"`
		}
		if err := json.Unmarshal(client, &fields); err == nil && fields.Tag != "" {
			taken[fields.Tag] = struct{}{}
		}
	}
	tag := defaultHTTPClientTag
	for i := 2; ; i++ {
		if _, exists := taken[tag]; !exists {
			return tag
		}
		tag = defaultHTTPClientTag + "-" + strconv.Itoa(i)
	}
}

// hasImplicitHTTPClientRuleSet reports whether any remote rule-set would fall
// back to the implicit default HTTP client.
func hasImplicitHTTPClientRuleSet(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var ruleSets []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &ruleSets); err != nil {
		return false
	}
	for _, ruleSet := range ruleSets {
		var ruleSetType string
		if err := json.Unmarshal(ruleSet["type"], &ruleSetType); err != nil || ruleSetType != "remote" {
			continue
		}
		if httpClient, ok := ruleSet["http_client"]; !ok || isEmptyRawJSON(httpClient) {
			return true
		}
	}
	return false
}

func isEmptyRawJSON(raw json.RawMessage) bool {
	switch string(raw) {
	case "", "null", `""`, "{}", "[]":
		return true
	}
	return false
}

// inMaintenance reports whether the operator has asked for the core to stay
// stopped. It is checked here rather than at each caller because five different
// paths start the core -- boot, the five-second watchdog, every config save,
// the scheduled traffic reset and a base config change -- and a maintenance
// mode that any one of them could undo would not be one.
func (s *ConfigService) inMaintenance() bool {
	maintenance, err := s.SettingService.GetMaintenance()
	if err != nil {
		logger.Warning("unable to read maintenance setting, assuming off:", err)
		return false
	}
	return maintenance
}

// StartCore starts the core if it is not already running. It does not queue:
// the five-second watchdog calls this, so a caller that finds a sequence in
// flight returns rather than piling up behind it.
func (s *ConfigService) StartCore() error {
	if !lifecycleMu.TryLock() {
		return nil
	}
	defer lifecycleMu.Unlock()
	return s.startCoreLocked(false)
}

// startCoreLocked starts the core. The caller must hold lifecycleMu.
// bypassCooldown is set for operator actions, so a recent failure cannot make
// a button press silently do nothing.
func (s *ConfigService) startCoreLocked(bypassCooldown bool) error {
	// Re-checked under the lock: maintenance can be switched on while this
	// goroutine was waiting.
	if s.inMaintenance() {
		return nil
	}
	if corePtr.IsRunning() {
		return nil
	}
	if !bypassCooldown && coolingDown() {
		logger.Info("start core cooldown ", startCooldown/time.Second, " seconds")
		return nil
	}

	logger.Info("starting core")
	rawConfig, err := s.GetConfig("")
	if err != nil {
		return err
	}
	if err = corePtr.Start(*rawConfig); err != nil {
		failMu.Lock()
		lastStartFailTime = time.Now()
		failMu.Unlock()
		logger.Error("start sing-box err:", err.Error())
		return err
	}
	// Cleared on success, or one failure arms the cooldown forever.
	failMu.Lock()
	lastStartFailTime = time.Time{}
	failMu.Unlock()
	logger.Info("sing-box started")
	return nil
}

// coolingDown reports whether a start failed recently enough that the watchdog
// should hold off.
func coolingDown() bool {
	failMu.Lock()
	defer failMu.Unlock()
	return time.Since(lastStartFailTime) < startCooldown
}

// RestartCore stops and starts the core as one sequence. It blocks rather than
// bailing out like StartCore, so an operator action cannot report success with
// the core left down.
func (s *ConfigService) RestartCore() error {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()

	if s.inMaintenance() {
		return common.NewError("core is stopped for maintenance")
	}
	if err := s.stopCoreLocked(); err != nil {
		return err
	}
	return s.startCoreLocked(true)
}

func (s *ConfigService) restartCoreWithConfig(config json.RawMessage) error {
	if !lifecycleMu.TryLock() {
		return nil
	}
	defer lifecycleMu.Unlock()

	if s.inMaintenance() {
		// The config is saved either way; it takes effect when the core is
		// started again.
		return nil
	}

	if corePtr.IsRunning() {
		if err := corePtr.Stop(); err != nil {
			logger.Error("restart sing-box err (stop):", err.Error())
			return err
		}
	}
	rawConfig, err := s.GetConfig(string(config))
	if err != nil {
		logger.Error("restart sing-box err (get config):", err.Error())
		return err
	}
	if err := corePtr.Start(*rawConfig); err != nil {
		logger.Error("restart sing-box err (start):", err.Error())
		return err
	}
	logger.Info("sing-box restarted with new config")
	return nil
}

// SetMaintenance takes the core out of service, or puts it back. The setting is
// written first so the watchdog will not restart what was just stopped, and the
// blocking lock means an in-flight start has finished before we look at
// IsRunning().
func (s *ConfigService) SetMaintenance(enabled bool) error {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()

	if err := s.SettingService.SetMaintenance(enabled); err != nil {
		return err
	}
	if enabled {
		if !corePtr.IsRunning() {
			return nil
		}
		logger.Warning("maintenance mode on: stopping core, clients cannot connect until it is turned off")
		return s.stopCoreLocked()
	}
	logger.Info("maintenance mode off: starting core")
	return s.startCoreLocked(true)
}

func (s *ConfigService) StopCore() error {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	return s.stopCoreLocked()
}

// stopCoreLocked stops the core. The caller must hold lifecycleMu.
func (s *ConfigService) stopCoreLocked() error {
	if err := corePtr.Stop(); err != nil {
		return err
	}
	logger.Info("sing-box stopped")
	return nil
}

func (s *ConfigService) CheckOutbound(tag string, link string) core.CheckOutboundResult {
	if tag == "" {
		return core.CheckOutboundResult{Error: "missing query parameter: tag"}
	}
	if corePtr == nil {
		return core.CheckOutboundResult{Error: "core not running"}
	}
	return corePtr.CheckOutbound(tag, link)
}

func (s *ConfigService) Save(obj string, act string, data json.RawMessage, initUsers string, loginUser string, hostname string) ([]string, error) {
	var err error
	var objs []string = []string{obj}
	// Set when the config object changed. The restart waits for the commit, or
	// a later rollback leaves the core running a config that was never saved.
	var restartWith json.RawMessage

	db := database.GetDB()
	tx := db.Begin()
	defer func() {
		// A panic leaves err nil, which would otherwise commit a half-applied
		// transaction while gin tells the operator the save failed.
		if r := recover(); r != nil {
			tx.Rollback()
			panic(r)
		}
		if err != nil {
			tx.Rollback()
			return
		}
		if cErr := tx.Commit().Error; cErr != nil {
			logger.Error("failed to commit config save: ", cErr)
			return
		}
		// zhdata inbounds are external processes kept in sync through the
		// admin API rather than the embedded core (service/zhdata.go). Any
		// client or inbound change alters the user set they should serve;
		// the push runs after the commit so the process sees what was
		// really saved, and a zhdata process that is down is a warning,
		// never a failed panel operation. The relay state rides along:
		// it is pure inbound options, so the same hook covers it (contract §6).
		if obj == "clients" || obj == "inbounds" {
			PushZhdataUsers(database.GetDB())
			PushZhdataRelay(database.GetDB())
			// Port pool, backend, decoy and session caps are launch arguments of
			// a process the panel does not embed, so saving an inbound has to
			// align the unit too -- otherwise the UI says 45501-45564 while the
			// process still binds 49888-49919 and clients cannot connect
			// (service/zhdata_unit.go). Runs after the push so a restarted
			// process picks the users up from the view immediately.
			SyncZhdataServices(database.GetDB())
		}
		// A client's bandwidth cap lives in its group and is read per
		// connection, so a save that touched one has to push a fresh table.
		// Reloading on every save is cheaper than working out which ones did.
		s.ReloadGroupLimits()
		// Same for the per-user device limits: a devs change in the panel must
		// reach the core immediately, not wait for the next full config rebuild.
		s.ReloadDeviceLimits()
		if restartWith != nil {
			// Detached: a restart takes seconds and this is an HTTP handler.
			// The recover is required -- a panic here is outside gin's reach.
			go func() {
				defer func() {
					if r := recover(); r != nil {
						logger.Error("panic while restarting core with new config: ", r)
					}
				}()
				_ = s.restartCoreWithConfig(restartWith)
			}()
			return
		}
		// Try to start core if it is not running
		if !corePtr.IsRunning() {
			s.StartCore()
		}
	}()

	switch obj {
	case "clients":
		var inboundIds []uint
		inboundIds, err = s.ClientService.Save(tx, act, data, hostname)
		if err == nil && len(inboundIds) > 0 {
			objs = append(objs, "inbounds")
			err = s.InboundService.UpdateInboundsUsers(tx, inboundIds)
			if err != nil {
				return nil, common.NewErrorf("failed to update users for inbounds: %v", err)
			}
		}
	case "tls":
		err = s.TlsService.Save(tx, act, data, hostname)
		objs = append(objs, "clients", "inbounds")
	case "inbounds":
		err = s.InboundService.Save(tx, act, data, initUsers, hostname)
		objs = append(objs, "clients")
	case "outbounds":
		err = s.OutboundService.Save(tx, act, data)
	case "services":
		err = s.ServicesService.Save(tx, act, data)
	case "endpoints":
		err = s.EndpointService.Save(tx, act, data)
	case "config":
		err = s.SettingService.SaveConfig(tx, data)
		if err != nil {
			return nil, err
		}
		configData := make(json.RawMessage, len(data))
		copy(configData, data)
		restartWith = configData
	case "settings":
		err = s.SettingService.Save(tx, data)
	default:
		return nil, common.NewError("unknown object: ", obj)
	}
	if err != nil {
		return nil, err
	}

	dt := time.Now().Unix()
	err = tx.Create(&model.Changes{
		DateTime: dt,
		Actor:    loginUser,
		Key:      obj,
		Action:   act,
		Obj:      data,
	}).Error
	if err != nil {
		return nil, err
	}

	LastUpdate = time.Now().Unix()

	return objs, nil
}

func (s *ConfigService) CheckChanges(lu string) (bool, error) {
	if lu == "" {
		return true, nil
	}
	intLu, err := strconv.ParseInt(lu, 10, 64)
	if err != nil {
		return false, err
	}
	if LastUpdate == 0 {
		db := database.GetDB()
		var count int64
		err := db.Model(model.Changes{}).Where("date_time > ?", intLu).Count(&count).Error
		if err == nil {
			LastUpdate = time.Now().Unix()
		}
		return count > 0, err
	}
	return LastUpdate > intLu, nil
}

func (s *ConfigService) GetChanges(actor string, chngKey string, count string) []model.Changes {
	c, _ := strconv.Atoi(count)
	db := database.GetDB()
	tx := db.Model(model.Changes{}).Where("`id` > 0")
	if len(actor) > 0 {
		tx = tx.Where("`actor` = ?", actor)
	}
	if len(chngKey) > 0 {
		tx = tx.Where("`key` = ?", chngKey)
	}
	var chngs []model.Changes
	err := tx.Order("`id` desc").Limit(c).Scan(&chngs).Error
	if err != nil {
		logger.Warning(err)
	}
	return chngs
}

// GetClientChanges returns one user's operation log, newest first: the
// changes rows whose object belongs to that client. Key "clients" carries
// four obj shapes -- panel saves and edits store the whole client object
// (obj.name), delete stores the bare id, the jobs store the bare encoded
// name (service/client.go), and the global traffic reset stores "all" -- so
// name and id are both matched, plus the global rows.
//
// json_valid guards json_extract: one malformed obj would otherwise fail the
// whole query, and CASE keeps that guard even if the planner reorders the
// conjunction. The scalar shapes are read back with json_extract(obj, '$'),
// which decodes them to their value; the id is bound as an integer because
// SQLite never equates a TEXT expression with an INTEGER one.
func (s *ConfigService) GetClientChanges(name string, id int64, count string) []model.Changes {
	c, _ := strconv.Atoi(count)
	if c <= 0 {
		c = 200
	}
	db := database.GetDB()
	// One OR group: the shapes are alternatives. And-ing separate groups made
	// every row have to satisfy all of them at once, which matched nothing.
	cond := "(CASE WHEN json_valid(obj) THEN json_extract(obj, '$.name') END) = ?" +
		" OR (CASE WHEN json_valid(obj) THEN json_extract(obj, '$') END) = ?"
	vals := []interface{}{name, name}
	if id > 0 {
		cond += " OR (CASE WHEN json_valid(obj) THEN json_extract(obj, '$.id') END) = ?" +
			" OR (CASE WHEN json_valid(obj) THEN json_extract(obj, '$') END) = ?"
		vals = append(vals, id, id)
	}
	// The obj column holds json.RawMessage, which binds as BLOB: a bare
	// `obj = ?` compares BLOB against the TEXT parameter and SQLite orders
	// storage classes before values, so it never matches. Cast first.
	cond += " OR CAST(obj AS TEXT) = ?"
	vals = append(vals, `"all"`)

	tx := db.Model(model.Changes{}).
		Where("`id` > 0 AND `key` = ?", "clients").
		Where(cond, vals...)
	var chngs []model.Changes
	err := tx.Order("`id` desc").Limit(c).Scan(&chngs).Error
	if err != nil {
		logger.Warning(err)
	}
	return chngs
}
