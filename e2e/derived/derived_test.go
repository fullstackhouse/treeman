//go:build e2e

// Derived entries (FSH P5, `databases[].derived_from`) against a real
// Postgres and OpenSearch 2.19.1. The opensearch entry derives from the
// postgres entry: its seed reads the worktree's own Postgres database and
// indexes the `products` table behind an alias, the shape of an app's
// reindex command. Two worktrees of one repository share a store, and the
// test walks them through the states a derived entry meets, in order:
//
//  1. a cold build: the seed reads Postgres only once the Postgres prepare
//     has finished, so the index's template holds what the database's
//     template holds;
//  2. a second worktree: both entries restore from their templates, and
//     the seed does not run;
//  3. Postgres left as it was: the index is left as it is, the app's own
//     writes included;
//  4. the index's prefix gone while Postgres was left as it was: rebuilt in
//     place from the database as it stands, and not snapshotted;
//  5. a Postgres input change: Postgres is reset, the index is seeded from
//     it into a new template, and the second worktree restores both.
package derived_e2e

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/stubbedev/treeman/e2e/harness"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
)

const (
	pgDSN = "postgres://postgres:pgpw@127.0.0.1:15572/%s?sslmode=disable"
	osURL = "http://127.0.0.1:19292"

	// The repository's .treeman.yaml. The seed names the worktree's own
	// database through {slug}, as the postgres entry's name_template does.
	treemanYAML = `connections:
  postgres:
    host: 127.0.0.1
    port: 15572
    user: postgres
    password: pgpw
  elasticsearch:
    url: ` + osURL + `
databases:
  - engine: postgres
    name_template: "tmd_{slug}"
    migrate:
      run: ./fixtures/migrate.sh
      env:
        DB_DATABASE: "{target_db}"
        PG_CONTAINER: treeman-e2e-derived-postgres
    inputs:
      - glob: "fixtures/migrations/*.sql"
        label: migrations
  - engine: opensearch
    key_prefix: "tmd_{slug}-"
    derived_from: postgres
    seed:
      run: ./fixtures/seed.sh
      env:
        PG_CONTAINER: treeman-e2e-derived-postgres
        PG_DB: "tmd_{slug}"
        OS_URL: ` + osURL + `
        SEED_LOG: seeds.log
`
)

func TestDerivedFromPostgres(t *testing.T) {
	harness.SkipIfNoDocker(t)
	// The worktrees' .treeman.yaml is the whole config: no global layer.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(harness.ComposeUp(t, harness.MustAbs(".")))
	waitForEngines(t)

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	wt1, wt2 := newWorktree(t), newWorktree(t)
	one := harness.NewEnvShared(t, st, wt1, "feature-one")
	two := sameRepo(t, one, wt2, "feature-two")
	cfg := loadConfig(t, wt1)

	var (
		db1, db2   string // each worktree's Postgres database
		idx1, idx2 string // each worktree's index prefix
		pgFP       string // Postgres's first fingerprint
		idxFP      string // the index's first fingerprint, Postgres's folded in
		idxTmpl    string // the index's first template prefix
	)

	step(t, "cold build", func(t *testing.T) {
		after := lastEventID(t, one)
		pg, idx := run(t, one, cfg)
		wantFlags(t, "postgres", pg, false, false)
		wantFlags(t, "index", idx, false, false)
		if idx.TemplateName == "" {
			t.Fatal("index: the cold build recorded no template")
		}
		db1, idx1 = pg.SourceDB, idx.SourceDB
		pgFP, idxFP, idxTmpl = pg.Fingerprint, idx.Fingerprint, idx.TemplateName
		assertSourceFirst(t, one, after)
		// The seed read all three rows of the migrated database, and the
		// template holds the same. A seed started alongside the migrate
		// fails instead: 001_init.sql keeps its table uncommitted for a
		// second.
		wantSeeds(t, wt1, idx1+" 3")
		wantDocs(t, idx1+"products", 3)
		wantDocs(t, idxTmpl+"products", 3)
	})

	step(t, "second worktree restores both templates", func(t *testing.T) {
		pg, idx := run(t, two, cfg)
		wantFlags(t, "postgres", pg, true, false)
		wantFlags(t, "index", idx, true, false)
		if pg.Fingerprint != pgFP || idx.Fingerprint != idxFP || idx.TemplateName != idxTmpl {
			t.Fatalf("want the first worktree's fingerprints and template (%.12s, %.12s, %s), got %.12s, %.12s, %s",
				pgFP, idxFP, idxTmpl, pg.Fingerprint, idx.Fingerprint, idx.TemplateName)
		}
		db2, idx2 = pg.SourceDB, idx.SourceDB
		wantSeeds(t, wt2)
		wantRows(t, db2, 3)
		// Read through the alias the restore re-created under this prefix.
		wantDocs(t, idx2+"products", 3)
	})

	step(t, "postgres left as it was leaves the index", func(t *testing.T) {
		// The app's own writes since: a row, and the document it indexed
		// for that row.
		pgExec(t, db1, "INSERT INTO products (id, name) VALUES (99, 'Live')")
		osDo(t, http.MethodPut, "/"+idx1+"products/_doc/99?refresh=true", `{"name":"Live"}`)
		pg, idx := run(t, one, cfg)
		wantFlags(t, "postgres", pg, true, true)
		wantFlags(t, "index", idx, true, true)
		if idx.Fingerprint != idxFP {
			t.Errorf("index fingerprint moved: %.12s → %.12s", idxFP, idx.Fingerprint)
		}
		wantSeeds(t, wt1, idx1+" 3")
		wantRows(t, db1, 4)
		wantDocs(t, idx1+"products", 4)
	})

	step(t, "index prefix gone is rebuilt in place", func(t *testing.T) {
		before := templates(t, one)
		osDo(t, http.MethodDelete, "/"+idx1+"products-v1", "")
		pg, idx := run(t, one, cfg)
		wantFlags(t, "postgres", pg, true, true)
		wantFlags(t, "index", idx, false, false)
		if idx.Fingerprint != idxFP || idx.TemplateName != "" {
			t.Errorf("want a rebuild at %.12s with no template, got %.12s and template %q",
				idxFP, idx.Fingerprint, idx.TemplateName)
		}
		// Seeded from the database as it stands, the live row included...
		wantSeeds(t, wt1, idx1+" 3", idx1+" 4")
		wantDocs(t, idx1+"products", 4)
		// ...which is not template state, so nothing was snapshotted.
		wantDocs(t, idxTmpl+"products", 3)
		if got := templates(t, one); !slices.Equal(got, before) {
			t.Errorf("snapshot rows changed: %v → %v", before, got)
		}
		// Recorded as built at its fingerprint, so the next prepare leaves it.
		if got := builtAt(t, one, idx1); got != idxFP {
			t.Errorf("built-at = %.12s, want %.12s", got, idxFP)
		}
		_, idx = run(t, one, cfg)
		wantFlags(t, "index, next prepare", idx, true, true)
		wantSeeds(t, wt1, idx1+" 3", idx1+" 4")
	})

	step(t, "postgres reset by an input change rebuilds the index into a new template", func(t *testing.T) {
		addMigration(t, wt1)
		after := lastEventID(t, one)
		pg, idx := run(t, one, cfg)
		wantFlags(t, "postgres", pg, false, false)
		wantFlags(t, "index", idx, false, false)
		if pg.Fingerprint == pgFP {
			t.Fatalf("postgres fingerprint unchanged after the input change: %.12s", pgFP)
		}
		if idx.Fingerprint == idxFP || idx.TemplateName == "" || idx.TemplateName == idxTmpl {
			t.Fatalf("want a new index fingerprint and template, got %.12s and %q (first: %.12s, %s)",
				idx.Fingerprint, idx.TemplateName, idxFP, idxTmpl)
		}
		assertSourceFirst(t, one, after)
		// The reset dropped the live row, and the seed read the database
		// at its new template state.
		wantRows(t, db1, 5)
		wantSeeds(t, wt1, idx1+" 3", idx1+" 4", idx1+" 5")
		wantDocs(t, idx1+"products", 5)
		wantDocs(t, idx.TemplateName+"products", 5)
		wantDocs(t, idxTmpl+"products", 3) // the earlier template stays cached

		// The second worktree takes the same change and restores both new
		// templates.
		addMigration(t, wt2)
		pgTwo, idxTwo := run(t, two, cfg)
		wantFlags(t, "postgres, second worktree", pgTwo, true, false)
		wantFlags(t, "index, second worktree", idxTwo, true, false)
		if pgTwo.Fingerprint != pg.Fingerprint || idxTwo.Fingerprint != idx.Fingerprint || idxTwo.TemplateName != idx.TemplateName {
			t.Fatalf("second worktree: want %.12s, %.12s, %s, got %.12s, %.12s, %s",
				pg.Fingerprint, idx.Fingerprint, idx.TemplateName, pgTwo.Fingerprint, idxTwo.Fingerprint, idxTwo.TemplateName)
		}
		wantSeeds(t, wt2)
		wantRows(t, db2, 5)
		wantDocs(t, idx2+"products", 5)
	})
}

// step runs one stage of the walk. Each stage starts from the state the
// one before it left, so the first failure stops the walk.
func step(t *testing.T, name string, fn func(t *testing.T)) {
	t.Helper()
	if !t.Run(name, fn) {
		t.FailNow()
	}
}

func waitForEngines(t *testing.T) {
	t.Helper()
	harness.WaitForReady(t, "postgres:15572", 60*time.Second, func() error {
		db, err := sql.Open("pgx", fmt.Sprintf(pgDSN, "postgres"))
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return db.PingContext(ctx)
	})
	harness.WaitForReady(t, "opensearch:19292", 120*time.Second, func() error {
		resp, err := http.Get(osURL + "/_cluster/health?wait_for_status=yellow&timeout=5s")
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("cluster health: %s", resp.Status)
		}
		return nil
	})
}

// newWorktree lays out one checkout: the fixtures and .treeman.yaml.
func newWorktree(t *testing.T) string {
	t.Helper()
	wt := t.TempDir()
	copyTree(t, "fixtures", filepath.Join(wt, "fixtures"))
	harness.WriteFile(t, wt, ".treeman.yaml", treemanYAML)
	return wt
}

// sameRepo registers wt as another worktree of env's repository.
func sameRepo(t *testing.T, env *harness.Env, wt, branch string) *harness.Env {
	t.Helper()
	sl := slug.For(wt, branch)
	id, err := env.Store.EnsureWorktree(env.Ctx, env.RepoID, wt, sl.Value, branch)
	if err != nil {
		t.Fatalf("register worktree %s: %v", wt, err)
	}
	return &harness.Env{
		Ctx: env.Ctx, Store: env.Store, RepoID: env.RepoID, WTID: id,
		Slug: sl, RepoPath: env.RepoPath, WTPath: wt,
	}
}

// loadConfig reads the worktree's .treeman.yaml through the YAML layers
// and validation, so derived_from travels the path a user's config does.
func loadConfig(t *testing.T, wt string) *config.Config {
	t.Helper()
	cfg, err := config.LoadLayered(wt)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if len(cfg.Databases) != 2 || cfg.Databases[1].DerivedFrom != "postgres" {
		t.Fatalf("want the opensearch entry derived from postgres, got %+v", cfg.Databases)
	}
	return &cfg
}

// addMigration is the input change: one more migration, two more rows.
func addMigration(t *testing.T, wt string) {
	t.Helper()
	harness.WriteFile(t, wt, "fixtures/migrations/002_more.sql",
		"INSERT INTO products (id, name) VALUES (4, 'Sprocket'), (5, 'Gizmo');\n")
}

// run prepares env's worktree and returns the outcome of each entry. A
// failed prepare prints the worktree's migrate and seed logs first.
func run(t *testing.T, env *harness.Env, cfg *config.Config) (pg, idx prepare.Outcome) {
	t.Helper()
	outs, err := prepare.Run(env.Ctx, cfg, env.WTPath, env.Slug, env.Store, env.RepoID, env.WTID, nil)
	if err != nil {
		logs, _ := filepath.Glob(filepath.Join(env.WTPath, ".treeman-hooks", "*.log"))
		for _, p := range logs {
			b, _ := os.ReadFile(p)
			t.Logf("── %s\n%s", filepath.Base(p), b)
		}
		t.Fatalf("prepare %s: %v", env.Slug.Value, err)
	}
	for _, o := range outs {
		switch o.Engine {
		case "postgres":
			pg = o
		case "opensearch":
			idx = o
		}
	}
	if pg.Engine == "" || idx.Engine == "" {
		t.Fatalf("want an outcome per entry, got %+v", outs)
	}
	for _, o := range []prepare.Outcome{pg, idx} {
		t.Logf("%-10s %s cache_hit=%t reused=%t template=%q fingerprint=%.12s incremental_base=%.12s",
			o.Engine, o.SourceDB, o.CacheHit, o.Reused, o.TemplateName, o.Fingerprint, o.IncrementalBase)
	}
	return pg, idx
}

func wantFlags(t *testing.T, what string, o prepare.Outcome, cacheHit, reused bool) {
	t.Helper()
	if o.CacheHit != cacheHit || o.Reused != reused {
		t.Errorf("%s: cache_hit=%t reused=%t, want %t and %t", what, o.CacheHit, o.Reused, cacheHit, reused)
	}
}

// assertSourceFirst fails unless the index's first prepare event since
// `after` comes later than the last one Postgres wrote: the derived entry
// started only once the Postgres prepare had finished.
func assertSourceFirst(t *testing.T, env *harness.Env, after int64) {
	t.Helper()
	evs, err := env.Store.QueryEvents(env.Ctx, store.EventFilter{
		WorktreeID: env.WTID,
		EventTypes: []string{store.EvtPrepareStart, store.EvtPrepareEnd},
		AfterID:    after,
	})
	if err != nil {
		t.Fatalf("query events: %v", err)
	}
	var lastSource, firstIndex int64
	for _, e := range evs {
		var p struct {
			Engine string `json:"engine"`
		}
		_ = json.Unmarshal([]byte(e.PayloadJSON), &p)
		switch p.Engine {
		case "postgres":
			lastSource = max(lastSource, e.ID)
		case "elasticsearch", "opensearch":
			if firstIndex == 0 || e.ID < firstIndex {
				firstIndex = e.ID
			}
		}
	}
	if lastSource == 0 || firstIndex == 0 {
		t.Fatalf("want prepare events from both entries after event %d, got %d events", after, len(evs))
	}
	if firstIndex < lastSource {
		t.Errorf("the index wrote prepare event %d before Postgres finished (its last: %d)", firstIndex, lastSource)
	}
}

func lastEventID(t *testing.T, env *harness.Env) int64 {
	t.Helper()
	var id int64
	if err := env.Store.DB.QueryRowContext(env.Ctx, `SELECT COALESCE(MAX(id), 0) FROM events`).Scan(&id); err != nil {
		t.Fatalf("last event id: %v", err)
	}
	return id
}

// templates lists the repository's snapshot rows as "<engine> <fingerprint>".
func templates(t *testing.T, env *harness.Env) []string {
	t.Helper()
	rows, err := env.Store.ListSnapshotsForRepo(env.Ctx, env.RepoID)
	if err != nil {
		t.Fatalf("list snapshots: %v", err)
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Engine+" "+r.Fingerprint)
	}
	slices.Sort(out)
	return out
}

func builtAt(t *testing.T, env *harness.Env, prefix string) string {
	t.Helper()
	fp, _, err := env.Store.GetTemplateBuilt(env.Ctx, env.WTID, prefix, "opensearch", "")
	if err != nil {
		t.Fatalf("built-at of %s: %v", prefix, err)
	}
	return fp
}

// wantSeeds compares the runs of the index's seed in wt, oldest first,
// each "<prefix> <rows it read>".
func wantSeeds(t *testing.T, wt string, want ...string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(wt, "seeds.log"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read seed log: %v", err)
	}
	var got []string
	for _, l := range strings.Split(string(b), "\n") {
		if l != "" {
			got = append(got, l)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("seed runs = %q, want %q", got, want)
	}
}

// wantRows checks the products table of a Postgres database. The
// connection closes before returning, so it never blocks a later drop.
func wantRows(t *testing.T, dbName string, want int) {
	t.Helper()
	db, err := sql.Open("pgx", fmt.Sprintf(pgDSN, dbName))
	if err != nil {
		t.Fatalf("open %s: %v", dbName, err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRowContext(context.Background(), "SELECT count(*) FROM products").Scan(&n); err != nil {
		t.Fatalf("count %s.products: %v", dbName, err)
	}
	if n != want {
		t.Errorf("%s.products has %d rows, want %d", dbName, n, want)
	}
}

func pgExec(t *testing.T, dbName, stmt string) {
	t.Helper()
	db, err := sql.Open("pgx", fmt.Sprintf(pgDSN, dbName))
	if err != nil {
		t.Fatalf("open %s: %v", dbName, err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(context.Background(), stmt); err != nil {
		t.Fatalf("%s: %q: %v", dbName, stmt, err)
	}
}

// wantDocs checks the document count of an index or alias.
func wantDocs(t *testing.T, target string, want int) {
	t.Helper()
	var out struct {
		Count int `json:"count"`
	}
	body := osDo(t, http.MethodGet, "/"+target+"/_count", "")
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("parse count of %s: %v: %s", target, err, body)
	}
	if out.Count != want {
		t.Errorf("%s holds %d documents, want %d", target, out.Count, want)
	}
}

// osDo sends one request to OpenSearch and fails the test on anything
// but a 2xx.
func osDo(t *testing.T, method, path, body string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, osURL+path, rd)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	if resp.StatusCode/100 != 2 {
		t.Fatalf("%s %s: %s: %s", method, path, resp.Status, b)
	}
	return b
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		s, d := filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())
		if e.IsDir() {
			copyTree(t, s, d)
			continue
		}
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(s)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(d, body, info.Mode()); err != nil {
			t.Fatal(err)
		}
	}
}
