//go:build integration

package events

import (
	"context"
	"regexp"
	"testing"

	"github.com/Dentsun/allowance/internal/dbtest"
)

// B26: a status the purchases table allows is either one a purchase passes through or one with an event, so a status
// added to the table cannot end a purchase without telling the owner.
func TestEvents_B26_EveryEndingStatusHasAnEventType(t *testing.T) {
	pool := dbtest.New(t)
	var def string
	err := pool.QueryRow(context.Background(), `select pg_get_constraintdef(oid) from pg_constraint
		where conrelid = 'purchases'::regclass and contype = 'c' and pg_get_constraintdef(oid) like '%status%'`).Scan(&def)
	if err != nil {
		t.Fatal(err)
	}
	statuses := regexp.MustCompile(`'([a-z_]+)'`).FindAllStringSubmatch(def, -1)
	if len(statuses) == 0 {
		t.Fatalf("no statuses in %s", def)
	}
	for _, m := range statuses {
		status := m[1]
		_, ends := typeOfStatus[status]
		if open := status == "reserved" || status == "paying"; ends == open {
			t.Errorf("status %q: has an event type %v, a purchase still in progress %v; each must be exactly one", status, ends, open)
		}
	}
}
