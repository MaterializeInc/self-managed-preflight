package probe

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/jackc/pgx/v5"
)

func TestFreeConnections(t *testing.T) {
	r := DBResult{MaxConnections: 500, Reserved: 3, OtherConns: 97, UserLimit: -1, DatabaseLimit: -1}
	if r.Free() != 400 {
		t.Error(r.Free())
	}
	r.UserLimit, r.UserConns = 100, 10
	if r.Free() != 90 {
		t.Error(r.Free())
	}
	r.DatabaseLimit, r.DatabaseConns = 50, 20
	if r.Free() != 30 {
		t.Error(r.Free())
	}
}

// TestDatabase needs a PostgreSQL server that holds nothing of value. Set
// PREFLIGHT_TEST_POSTGRES to the URL of an administrator on it.
func TestDatabase(t *testing.T) {
	admin := os.Getenv("PREFLIGHT_TEST_POSTGRES")
	if admin == "" {
		t.Skip("PREFLIGHT_TEST_POSTGRES is not set")
	}
	ctx := context.Background()
	c, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	drop := []string{"DROP DATABASE IF EXISTS pf_mz", "DROP DATABASE IF EXISTS pf_crm", "DROP ROLE IF EXISTS pf_mz", "DROP ROLE IF EXISTS pf_other"}
	exec := func(list ...string) {
		t.Helper()
		for _, q := range list {
			if _, err := c.Exec(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	exec(drop...)
	defer exec(drop...)
	exec("CREATE ROLE pf_mz LOGIN PASSWORD 'pf' CONNECTION LIMIT 20", "CREATE ROLE pf_other LOGIN PASSWORD 'pf'",
		"CREATE DATABASE pf_mz OWNER pf_mz CONNECTION LIMIT 15", "CREATE DATABASE pf_crm")
	as := func(user, db string) string {
		u, err := url.Parse(admin)
		if err != nil {
			t.Fatal(err)
		}
		u.User, u.Path = url.UserPassword(user, "pf"), "/"+db
		return u.String()
	}
	var others []*pgx.Conn
	defer func() {
		for _, o := range others {
			o.Close(ctx)
		}
	}()
	for i, u := range []string{as("pf_other", "pf_crm"), as("pf_other", "pf_crm"), as("pf_other", "pf_mz"), as("pf_mz", "pf_mz"), as("pf_mz", "pf_mz")} {
		o, err := pgx.Connect(ctx, u)
		if err != nil {
			t.Fatal(i, err)
		}
		others = append(others, o)
	}

	spec := Spec{RunID: "test", DBRate: 50, DBMultiple: 2, DBHold: Hold{P50Ms: 1000, P99Ms: 5000, MaxMs: 9000, Achieved: 0.5},
		DBRun: config.DBRun{DurationSeconds: 2, RampSeconds: 1, Connections: 50, PayloadBytes: 1024, Isolation: "read committed", MaxWriteGiB: 1}}
	quiet := func(string, ...any) {}
	res := RunDB(ctx, &Secrets{MetadataURL: as("pf_mz", "pf_mz")}, spec, quiet)
	if res.Error != "" || res.CreateError != "" || res.CleanupError != "" || !res.Reach.OK {
		t.Fatalf("%+v", res)
	}
	// An ordinary user must see the sessions of others.
	if res.OtherConns < 5 || res.UserConns != 2 || res.DatabaseConns != 3 || res.UserLimit != 20 || res.DatabaseLimit != 15 {
		t.Errorf("sessions: %+v", res)
	}
	if !strings.Contains(fmt.Sprint(res.OtherUsers), "pf_other") || !strings.Contains(fmt.Sprint(res.OtherDatabases), "pf_crm") {
		t.Errorf("others: %v %v", res.OtherUsers, res.OtherDatabases)
	}
	if len(res.Steps) != 2 || res.Steps[0].Errors != 0 || res.Steps[0].Capped || res.Steps[0].Connections > 12 || res.WALBytes < 100*1024 {
		t.Errorf("steps: %+v, %d bytes of log", res.Steps, res.WALBytes)
	}

	spec.DBRate, spec.DBRun.DurationSeconds, spec.DBRun.MaxWriteGiB = 500, 60, 0.001
	res = RunDB(ctx, &Secrets{MetadataURL: as("pf_mz", "pf_mz")}, spec, quiet)
	if len(res.Steps) != 1 || !res.Steps[0].Capped || res.Steps[0].Seconds > 30 || res.CleanupError != "" {
		t.Errorf("the limit on written data did not stop the test: %+v", res)
	}
	var left int
	m, err := pgx.Connect(ctx, as("pf_mz", "pf_mz"))
	if err != nil {
		t.Fatal(err)
	}
	others = append(others, m)
	if m.QueryRow(ctx, "SELECT count(*) FROM pg_namespace WHERE nspname LIKE 'mz_preflight%'").Scan(&left); left != 0 {
		t.Errorf("%d schemas left", left)
	}
}
