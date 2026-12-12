package users

import (
	"reflect"
	"testing"
)

// v14 turns the repeater.claim_request mail on for existing preferences,
// keeping every other choice, and leaves rows that already have it alone.
func TestMigrateV13DatabaseToV14(t *testing.T) {
	var extra []string
	for _, uid := range []string{"1", "2", "3", "4"} {
		extra = append(extra, `INSERT INTO users (id, email, display_name, password_hash, role, status, created_at)
			VALUES (`+uid+`, 'u`+uid+`@example.org', 'U`+uid+`', 'x', 'user', 'active', 1)`)
	}
	extra = append(extra,
		`INSERT INTO notification_prefs (user_id, enabled, events, unsub_token, updated_at) VALUES (1, 1, 'node.offline,node.battery', 't1', 1)`,
		`INSERT INTO notification_prefs (user_id, enabled, events, unsub_token, updated_at) VALUES (2, 0, '', 't2', 1)`,
		`INSERT INTO notification_prefs (user_id, enabled, events, unsub_token, updated_at) VALUES (3, 1, 'repeater.claim_request,node.offline', 't3', 1)`,
		// Notifications on with every event turned off: no mails chosen.
		`INSERT INTO notification_prefs (user_id, enabled, events, unsub_token, updated_at) VALUES (4, 1, '', 't4', 1)`,
	)
	st, err := openTestPostgres(t, buildPostgresAt(t, 13, extra...))
	if err != nil {
		t.Fatalf("Open v13 db: %v", err)
	}
	defer st.Close()
	if v, err := st.SchemaVersion(); err != nil || v != postgresSchemaVersion || v < 14 {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, postgresSchemaVersion)
	}
	for uid, want := range map[int64][]string{
		1: {NotifyNodeOffline, NotifyNodeBattery, NotifyRepeaterClaimRequest},
		2: {NotifyRepeaterClaimRequest},
		3: {NotifyNodeOffline, NotifyRepeaterClaimRequest},
		4: nil,
	} {
		p, err := st.getPrefs(uid)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Events) != len(want) || (len(want) > 0 && !reflect.DeepEqual(p.Events, want)) {
			t.Errorf("user %d events = %v; want %v", uid, p.Events, want)
		}
	}
	var raw string
	if err := st.db.QueryRow(`SELECT events FROM notification_prefs WHERE user_id = 3`).Scan(&raw); err != nil || raw != "repeater.claim_request,node.offline" {
		t.Fatalf("a row that had the event was rewritten: %q, %v", raw, err)
	}
	p2, _ := st.getPrefs(2)
	if p2.Enabled {
		t.Fatal("v14 turned a user's notifications on")
	}
}
