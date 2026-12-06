//go:build integration

package agents_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
)

// insertAgent stores an agent with a fresh key and returns the key.
func insertAgent(t *testing.T, pool *pgxpool.Pool, owner uuid.UUID, status string, expires *time.Time) string {
	t.Helper()
	k, err := agents.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	u := uuid.NewString()
	_, err = pool.Exec(context.Background(),
		`insert into agents (owner_id, name, key_hash, key_prefix, wallet_address, wallet_key_ref, status, expires_at)
		 values ($1, 'a', $2, $3, $4, $5, $6, $7)`, owner, k.Hash, k.Prefix, "0x"+u, u, status, expires)
	if err != nil {
		t.Fatal(err)
	}
	return k.Plain
}

func TestAuthenticate_ByStatus(t *testing.T) {
	pool := dbtest.New(t)
	var owner uuid.UUID
	if err := pool.QueryRow(context.Background(), `insert into owners (email, password_hash) values ('a@example.com', 'x') returning id`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	q := db.New(pool)
	for name, tc := range map[string]struct {
		status  string
		expires *time.Time
		ok      bool
	}{
		"active":  {"active", nil, true},
		"frozen":  {"frozen", nil, true},
		"expired": {"active", &past, true},
		"closed":  {"closed", nil, false},
	} {
		key := insertAgent(t, pool, owner, tc.status, tc.expires)
		got, err := agents.Authenticate(context.Background(), q, key)
		if tc.ok && (err != nil || got.Status != tc.status) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
		if !tc.ok && !errors.Is(err, agents.ErrInvalidKey) {
			t.Errorf("%s: err = %v, want ErrInvalidKey", name, err)
		}
	}
}

func TestAuthenticate_UnknownAndMalformedKeys(t *testing.T) {
	pool := dbtest.New(t)
	other, _ := agents.NewKey()
	for name, in := range map[string]string{"unknown": other.Plain, "empty": "", "wrong shape": "alw_short", "no prefix": other.Plain[4:]} {
		if _, err := agents.Authenticate(context.Background(), db.New(pool), in); !errors.Is(err, agents.ErrInvalidKey) {
			t.Errorf("%s: err = %v, want ErrInvalidKey", name, err)
		}
	}
}
