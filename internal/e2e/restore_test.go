package e2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/eval"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/plan"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

func (d payloadDB) text(sql string, args ...any) string {
	d.t.Helper()
	var s string
	if err := d.conn.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		d.t.Fatal(err)
	}
	return s
}

// textOf counts the rows that hold text of one trace.
func (d payloadDB) textOf(id string) string {
	d.t.Helper()
	return d.text(`SELECT format('payload rows %s, candidate answers with text %s, judge replies with text %s, member rows with detail %s',
		(SELECT count(*) FROM trace_payloads WHERE trace_id = $1),
		(SELECT count(*) FROM answers WHERE trace_id = $1 AND answer IS NOT NULL),
		(SELECT count(*) FROM attempts WHERE trace_id = $1 AND result IS NOT NULL),
		(SELECT count(*) FROM run_members WHERE trace_id = $1 AND detail IS NOT NULL))`, id)
}

// facts is everything a run holds apart from text: its counters, and each
// member's outcome, calls, costs and answer metadata.
func (d payloadDB) facts(runID string) string {
	d.t.Helper()
	return d.text(`SELECT string_agg(r, E'\n' ORDER BY r) FROM (
		SELECT format('run %s %s %s %s %s', status, admitted, reserved_micro_usd, spent_micro_usd, sealed_at) AS r FROM runs WHERE id = $1
		UNION ALL SELECT format('member %s %s %s %s %s %s %s', ordinal, trace_id, outcome, reason, source, codes, finished_at) FROM run_members WHERE run_id = $1
		UNION ALL SELECT format('attempt %s %s %s %s %s %s', trace_id, kind, status, reserved_micro_usd, actual_micro_usd, error_class) FROM attempts WHERE run_id = $1
		UNION ALL SELECT format('answer %s %s %s %s %s %s', trace_id, status, error_class, http_status, prompt_tokens, completion_tokens) FROM answers WHERE run_id = $1) s`, runID)
}

// written changes whenever any row of a run or a trace is written, even with
// the values it had: xmin is the transaction that wrote the row version.
func (d payloadDB) written() string {
	d.t.Helper()
	return d.text(`SELECT md5(string_agg(r, E'\n' ORDER BY r)) FROM (
		SELECT format('%s %s', xmin, x) AS r FROM runs x
		UNION ALL SELECT format('%s %s', xmin, x) FROM run_members x
		UNION ALL SELECT format('%s %s', xmin, x) FROM work x
		UNION ALL SELECT format('%s %s', xmin, x) FROM attempts x
		UNION ALL SELECT format('%s %s', xmin, x) FROM answers x
		UNION ALL SELECT format('%s %s', xmin, x) FROM trace_payloads x) s`)
}

// A backup taken before a purge brings the purged text back when it is
// restored. The operator keeps the purge records across the restore, and the
// cleanup job erases the text again and ends the member that was pending in
// the backup, as the purge did.
func TestPurgeOutlastsARestore(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, nil)
	run, _, err := plan.Import(ctx, w.st, w.cfg, runSpec(t, importSpec), judgedPairs(w.cases))
	if err != nil {
		t.Fatal(err)
	}
	w.work(run.Name)
	_, waiting := seed(t, w.st, "waiting", 2, 1000)
	pending := waiting[0]

	d := openPayloadDB(t, w.db.String())
	judged := d.text(`SELECT trace_id::text FROM run_members WHERE run_id = $1 AND source = 'judge' ORDER BY ordinal LIMIT 1`, run.ID)
	other := d.text(`SELECT trace_id::text FROM run_members WHERE run_id = $1 AND source = 'judge' ORDER BY ordinal OFFSET 1 LIMIT 1`, run.ID)
	const full = "payload rows 1, candidate answers with text 1, judge replies with text 2, member rows with detail 1"
	const none = "payload rows 0, candidate answers with text 0, judge replies with text 0, member rows with detail 0"
	for _, id := range []string{judged, other} {
		if got := d.textOf(id); got != full {
			t.Fatalf("judged trace %s before the purge: %s, want %s", id, got, full)
		}
	}
	facts := d.facts(run.ID)

	// The backup.
	ids := []string{judged, pending}
	tables := []string{"trace_payloads", "run_members", "answers", "attempts", "work"}
	for _, tb := range tables {
		d.exec(`CREATE TEMP TABLE kept_` + tb + ` (LIKE ` + tb + `)`)
		d.exec(`INSERT INTO kept_`+tb+` SELECT * FROM `+tb+` WHERE trace_id = ANY($1::uuid[])`, ids)
	}
	for _, id := range ids {
		if err := w.st.PurgeTrace(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	// The restore. Deleting a member deletes its answers, attempts and work.
	d.exec(`DELETE FROM run_members WHERE trace_id = ANY($1::uuid[])`, ids)
	d.exec(`DELETE FROM trace_payloads WHERE trace_id = ANY($1::uuid[])`, ids)
	for _, tb := range tables {
		d.exec(`INSERT INTO ` + tb + ` SELECT * FROM kept_` + tb)
	}
	if got := d.textOf(judged); got != full {
		t.Fatalf("judged trace after the restore: %s, want %s", got, full)
	}
	if got := outcomes(t, w.st, "waiting"); got["pending"] != 2 {
		t.Fatalf("waiting run after the restore: %v, want 2 pending", got)
	}

	if _, err := w.st.PurgeExpired(ctx, time.Hour, 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := d.textOf(judged); got != none {
		t.Errorf("purged trace after the cleanup: %s, want %s", got, none)
	}
	if got := d.textOf(other); got != full {
		t.Errorf("a trace that was not purged, after the cleanup: %s, want %s", got, full)
	}
	if got := d.facts(run.ID); got != facts {
		t.Errorf("the scored run changed apart from text:\n%s\nwant:\n%s", got, facts)
	}
	if got := outcomes(t, w.st, "waiting"); got["not_run/purged"] != 1 || got["pending"] != 1 || len(got) != 2 {
		t.Errorf("waiting run after the cleanup: %v, want 1 not_run/purged and 1 pending", got)
	}
	if n := d.text(`SELECT count(*)::text FROM work WHERE trace_id = $1`, pending); n != "0" {
		t.Errorf("the purged member has %s work rows after the cleanup", n)
	}
	if got := d.textOf(pending); got != none {
		t.Errorf("purged pending trace after the cleanup: %s, want %s", got, none)
	}

	before := d.written()
	if _, err := w.st.PurgeExpired(ctx, time.Hour, 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	if d.written() != before {
		t.Fatal("a second cleanup pass wrote rows")
	}
}

// A purge removes a trace's text and leaves what the report counts. The
// stored verdict of a judge call is a winner, reason codes and a position,
// never text, so the report's judge block is the same after the purge.
func TestPurgeKeepsTheJudgeVerdicts(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, nil)
	run, _, err := plan.Import(ctx, w.st, w.cfg, runSpec(t, importSpec), judgedPairs(w.cases))
	if err != nil {
		t.Fatal(err)
	}
	w.work(run.Name)
	d := openPayloadDB(t, w.db.String())
	decided := d.text(`SELECT trace_id::text FROM run_members WHERE run_id = $1 AND source = 'judge'
		AND outcome IN ('regression', 'improvement') ORDER BY ordinal LIMIT 1`, run.ID)

	judge := func() string {
		t.Helper()
		j := buildReport(t, w.st, run.Name, false).Evidence.Judge
		if j == nil || j.Agreed == 0 || j.FirstPositionRate == nil {
			t.Fatalf("judge block %+v, want agreed pairs and a first-position rate", j)
		}
		return string(chat.Marshal(j))
	}
	before := judge()
	if err := w.st.PurgeTrace(ctx, decided); err != nil {
		t.Fatal(err)
	}
	if got := judge(); got != before {
		t.Errorf("judge block after purging a judged trace:\n%s\nwant:\n%s", got, before)
	}

	known := map[string]bool{}
	for _, c := range eval.ReasonCodes {
		known[c] = true
	}
	for _, kind := range []string{store.KindJudgeAB, store.KindJudgeBA} {
		raw := d.text(`SELECT coalesce(result, '') FROM attempts WHERE trace_id = $1 AND kind = $2`, decided, kind)
		var v eval.JudgeResult
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&v); err != nil || (v.Winner != "stable" && v.Winner != "candidate") {
			t.Errorf("stored %s verdict of the purged trace is %q, want a decisive verdict and nothing else", kind, raw)
		}
		for _, c := range v.Reasons {
			if !known[c] {
				t.Errorf("stored %s verdict of the purged trace has the reason %q, which is not a reason code", kind, c)
			}
		}
	}
}
