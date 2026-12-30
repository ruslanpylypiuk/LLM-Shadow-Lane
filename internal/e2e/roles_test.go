package e2e

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The other tests in this package show that the scoped roles can do their
// jobs. This one shows what each of them cannot do.
func TestScopedRolesAreDenied(t *testing.T) {
	_, db := newDB(t)
	ctx := context.Background()
	const capture = `SELECT shadowlane_capture(gen_random_uuid(), now(), now() + interval '1 hour', '', 'a', 'b', 'm', false,
		'exact', 's', false, 1, 'd', 1, 1, 1, 1, 1, '{}', '{}')`

	for _, tc := range []struct {
		role    string
		allowed []string
		denied  []string
	}{
		{
			role:    "capture",
			allowed: []string{capture, `SELECT shadowlane_snapshot(gen_random_uuid(), now(), '{}')`},
			denied: []string{
				`SELECT count(*) FROM traces`,
				`SELECT request FROM trace_payloads`,
				`SELECT name FROM runs`,
				`INSERT INTO purges (trace_id) VALUES (gen_random_uuid())`,
				`DELETE FROM trace_payloads`,
				`SELECT shadowlane_grant_roles()`,
			},
		},
		{
			role: "worker",
			allowed: []string{
				`SELECT count(*) FROM trace_payloads`,
				`UPDATE runs SET spent_micro_usd = spent_micro_usd WHERE false`,
				`UPDATE run_members SET outcome = outcome WHERE false`,
				`DELETE FROM work WHERE false`,
			},
			denied: []string{
				capture,
				`UPDATE runs SET budget_micro_usd = budget_micro_usd * 10`,
				`UPDATE runs SET max_members = 1000000`,
				`UPDATE runs SET spec = '{}'`,
				`INSERT INTO runs (id, name, mode, status, spec, spec_digest, stable_revision, policy_revision, deadline, max_members, budget_micro_usd)
					VALUES (gen_random_uuid(), 'x', 'shadow', 'open', '{}', 'd', 'a', 'b', now(), 1, 1)`,
				`UPDATE run_members SET cohort = 'diagnostic'`,
				`UPDATE trace_payloads SET request = '{}'`,
				`DELETE FROM traces`,
				`DELETE FROM attempts`,
				`DELETE FROM answers`,
				`INSERT INTO calibrations (judge_endpoint, judge_model, rubric_digest, golden_digest, result) VALUES ('e', 'm', 'r', 'g', '{}')`,
				`SELECT count(*) FROM purges`,
			},
		},
		{
			role:    "report",
			allowed: []string{`SELECT count(*) FROM trace_payloads`, `SELECT count(*) FROM calibrations`, `SELECT count(*) FROM proxy_snapshots`},
			denied: []string{
				capture,
				`UPDATE runs SET status = 'sealed'`,
				`DELETE FROM work`,
				`INSERT INTO purges (trace_id) VALUES (gen_random_uuid())`,
				`DELETE FROM trace_payloads`,
			},
		},
	} {
		t.Run(tc.role, func(t *testing.T) {
			conn, err := pgx.Connect(ctx, scopedURL(t, db, tc.role))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(ctx)
			for _, q := range tc.allowed {
				if _, err := conn.Exec(ctx, q); err != nil {
					t.Errorf("allowed statement failed: %v\n%s", err, q)
				}
			}
			for _, q := range tc.denied {
				_, err := conn.Exec(ctx, q)
				var pg *pgconn.PgError
				if !errors.As(err, &pg) || pg.Code != "42501" {
					t.Errorf("want permission denied (42501), got %v\n%s", err, q)
				}
			}
			for _, q := range []string{`CREATE TABLE scratch (x int)`, `DROP TABLE traces`, `TRUNCATE traces CASCADE`} {
				if _, err := conn.Exec(ctx, q); err == nil {
					t.Errorf("a scoped role ran: %s", q)
				}
			}
		})
	}
}

// Rights are reset on every migrate, so a right handed out by mistake does
// not survive the next deploy and a role created after the first migration
// still gets its grants.
func TestMigrateResetsScopedRights(t *testing.T) {
	st, db := newDB(t)
	ctx := context.Background()
	owner, err := pgx.Connect(ctx, db.String())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close(ctx)
	if _, err := owner.Exec(ctx, `GRANT DELETE ON traces TO shadowlane_report; REVOKE EXECUTE ON FUNCTION shadowlane_capture FROM shadowlane_capture`); err != nil {
		t.Fatal(err)
	}
	if applied, err := st.Migrate(ctx); err != nil || len(applied) != 0 {
		t.Fatalf("second migrate: applied %v, err %v", applied, err)
	}
	var del, exec bool
	if err := owner.QueryRow(ctx, `SELECT has_table_privilege('shadowlane_report', 'traces', 'DELETE'),
		has_function_privilege('shadowlane_capture', 'shadowlane_capture(uuid, timestamptz, timestamptz, text, text, text, text, boolean, text, text, boolean, integer, text, double precision, double precision, double precision, integer, integer, text, text)', 'EXECUTE')`).Scan(&del, &exec); err != nil {
		t.Fatal(err)
	}
	if del || !exec {
		t.Fatalf("after migrate: report may delete traces = %v, capture may execute = %v", del, exec)
	}
	roles, err := st.Roles(ctx)
	if err != nil || len(roles) != 3 {
		t.Fatalf("roles = %v, err %v", roles, err)
	}
}
