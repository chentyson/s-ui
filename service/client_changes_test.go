package service

import (
	"encoding/json"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

// The per-user log has to see every obj shape the writers produce: panel
// saves and edits store the whole client object, delete stores the bare id,
// the jobs store the bare name, and the global reset stores "all". Rows of
// other keys, the neighbour user's rows, and a malformed obj must not leak
// in -- and the malformed row must not sink the query.
func TestClientChangesMatchEveryObjShape(t *testing.T) {
	db := clientTestDB(t)
	s := &ConfigService{}

	// H12015 has id 7; H12016 (id 8) is the neighbour that must stay out.
	rows := []model.Changes{
		{DateTime: 1, Actor: "shockfly", Key: "clients", Action: "edit", Obj: json.RawMessage(`{"id":7,"name":"H12015","volume":5}`)},
		{DateTime: 2, Actor: "DepleteJob", Key: "clients", Action: "disable", Obj: json.RawMessage(`"H12015"`)},
		{DateTime: 3, Actor: "shockfly", Key: "clients", Action: "del", Obj: json.RawMessage(`7`)},
		{DateTime: 4, Actor: "ResetTrafficJob", Key: "clients", Action: "reset", Obj: json.RawMessage(`"all"`)},
		{DateTime: 5, Actor: "shockfly", Key: "clients", Action: "edit", Obj: json.RawMessage(`{"id":8,"name":"H12016","volume":5}`)},
		{DateTime: 6, Actor: "shockfly", Key: "inbounds", Action: "edit", Obj: json.RawMessage(`{"name":"H12015"}`)},
		{DateTime: 7, Actor: "x", Key: "clients", Action: "edit", Obj: json.RawMessage(`not json`)},
	}
	for i := range rows {
		if err := db.Create(&rows[i]).Error; err != nil {
			t.Fatalf("seeding change row %d: %v", i+1, err)
		}
	}

	got := s.GetClientChanges("H12015", 7, "100")
	var actions []string
	for _, g := range got {
		actions = append(actions, g.Action)
	}
	// Newest first (id desc), and exactly the rows owned by H12015.
	want := []string{"reset", "del", "disable", "edit"}
	if len(actions) != len(want) {
		t.Fatalf("matched %d rows (%v), want %d (%v)", len(actions), actions, len(want), want)
	}
	for i := range want {
		if actions[i] != want[i] {
			t.Errorf("row %d: action = %q, want %q", i, actions[i], want[i])
		}
	}

	// Name only, no id: the bare-id delete row is no longer attributable,
	// everything else still is.
	got = s.GetClientChanges("H12015", 0, "100")
	actions = nil
	for _, g := range got {
		actions = append(actions, g.Action)
	}
	want = []string{"reset", "disable", "edit"}
	if len(actions) != len(want) {
		t.Fatalf("name-only matched %d rows (%v), want %d (%v)", len(actions), actions, len(want), want)
	}
	for i := range want {
		if actions[i] != want[i] {
			t.Errorf("name-only row %d: action = %q, want %q", i, actions[i], want[i])
		}
	}

	// The limit applies to the filtered set, not to the whole table.
	if n := len(s.GetClientChanges("H12015", 7, "2")); n != 2 {
		t.Errorf("limit 2 returned %d rows, want 2", n)
	}
}
