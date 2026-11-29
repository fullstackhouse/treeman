package prepare

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
)

// fakeES serves the slice of the Elasticsearch API prepareES drives — the
// version probe, prefix listing, delete, write-block, _clone, _recovery and
// alias reads — over a directory where each index is one file. A seed
// creates an index with a shell command, and a test reads what a clone or
// restore left behind.
func fakeES(t *testing.T, dir string) *httptest.Server {
	t.Helper()
	ack := []byte(`{"acknowledged":true}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/")
		switch {
		case r.Method == http.MethodGet && p == "":
			_, _ = w.Write([]byte(`{"version":{"number":"8.15.0"}}`))
		case r.Method == http.MethodGet && strings.HasPrefix(p, "_cat/indices/"):
			rows := []map[string]string{}
			for _, n := range indicesUnder(t, dir, strings.TrimSuffix(strings.TrimPrefix(p, "_cat/indices/"), "*")) {
				rows = append(rows, map[string]string{"index": n})
			}
			_ = json.NewEncoder(w).Encode(rows)
		case r.Method == http.MethodHead:
			if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
				w.WriteHeader(http.StatusNotFound)
			}
		case r.Method == http.MethodDelete:
			if err := os.Remove(filepath.Join(dir, p)); err != nil {
				w.WriteHeader(http.StatusNotFound)
			}
			_, _ = w.Write(ack)
		case r.Method == http.MethodPut && strings.HasSuffix(p, "/_settings"),
			r.Method == http.MethodPost && p == "_aliases":
			_, _ = w.Write(ack)
		case r.Method == http.MethodPost && strings.Contains(p, "/_clone/"):
			src, dst, _ := strings.Cut(p, "/_clone/")
			b, err := os.ReadFile(filepath.Join(dir, src))
			if err != nil {
				http.Error(w, `{"error":"index_not_found_exception"}`, http.StatusNotFound)
				return
			}
			if err := os.WriteFile(filepath.Join(dir, dst), b, 0o644); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(ack)
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/_recovery"):
			_, _ = fmt.Fprintf(w, `{%q:{"shards":[{"stage":"DONE"}]}}`, strings.TrimSuffix(p, "/_recovery"))
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/_alias"):
			_, _ = fmt.Fprintf(w, `{%q:{"aliases":{}}}`, strings.TrimSuffix(p, "/_alias"))
		default:
			http.Error(w, "fake es: unhandled "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func indicesUnder(t *testing.T, dir, prefix string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Errorf("fake es: %v", err)
		return nil
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

// fakeRedis serves the slice of RESP2 the Redis driver's prefix drop
// drives — SCAN … MATCH, in one page, and DEL — over an in-memory key set.
// HELLO is refused, so the client falls back to RESP2, and every other
// command is acknowledged. left lists the keys still set, sorted.
func fakeRedis(t *testing.T, keys ...string) (url string, left func() []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	set := map[string]bool{}
	for _, k := range keys {
		set[k] = true
	}
	reply := func(args []string) string {
		mu.Lock()
		defer mu.Unlock()
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			return "-ERR unknown command 'HELLO'\r\n"
		case "SCAN":
			var hits []string
			for i := 2; i+1 < len(args); i += 2 {
				if strings.EqualFold(args[i], "MATCH") {
					for k := range set {
						if ok, _ := path.Match(args[i+1], k); ok {
							hits = append(hits, k)
						}
					}
				}
			}
			var b strings.Builder
			fmt.Fprintf(&b, "*2\r\n$1\r\n0\r\n*%d\r\n", len(hits))
			for _, k := range hits {
				fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(k), k)
			}
			return b.String()
		case "DEL":
			n := 0
			for _, k := range args[1:] {
				if set[k] {
					delete(set, k)
					n++
				}
			}
			return fmt.Sprintf(":%d\r\n", n)
		default:
			return "+OK\r\n"
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				for {
					args, err := readRESPCommand(r)
					if err != nil || len(args) == 0 {
						return
					}
					if _, err := io.WriteString(c, reply(args)); err != nil {
						return
					}
				}
			}()
		}
	}()
	return "redis://" + ln.Addr().String() + "/0", func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Sorted(maps.Keys(set))
	}
}

// readRESPCommand reads one client command: an array of bulk strings.
func readRESPCommand(r *bufio.Reader) ([]string, error) {
	header := func(kind byte) (int, error) {
		line, err := r.ReadString('\n')
		if err != nil {
			return 0, err
		}
		if line[0] != kind {
			return 0, fmt.Errorf("fake redis: want %q, got %q", kind, line)
		}
		return strconv.Atoi(strings.TrimSpace(line[1:]))
	}
	n, err := header('*')
	if err != nil {
		return nil, err
	}
	args := make([]string, n)
	for i := range args {
		size, err := header('$')
		if err != nil {
			return nil, err
		}
		b := make([]byte, size+2)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, err
		}
		args[i] = string(b[:size])
	}
	return args, nil
}

// derivedFixture is one worktree with a sqlite "app database" and an
// opensearch index derived from it. The index's seed copies the database
// file into one index, so an index's content says which state of the
// database it was built from; it fails after writing while the worktree
// holds a `fail-seed` file.
type derivedFixture struct {
	t       *testing.T
	ctx     context.Context
	st      *store.Store
	repoID  int64
	wtID    int64
	wt      string // worktree root
	esDir   string // the fake cluster: one file per index
	seedLog string // one line per run of the index's seed
	cfg     *config.Config
}

const (
	derivedDB     = "data/app_wtslug.db" // the source database, relative to the worktree
	derivedPrefix = "idx_wtslug-"        // the derived entry's rendered key_prefix
	derivedIndex  = derivedPrefix + "docs"
)

func newDerivedFixture(t *testing.T, sourceMigrate string) *derivedFixture {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	wt := t.TempDir()
	repoID, err := st.EnsureRepo(ctx, wt, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.EnsureWorktree(ctx, repoID, wt, "wtslug", "develop")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wt, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &derivedFixture{
		t: t, ctx: ctx, st: st, repoID: repoID, wtID: wtID, wt: wt,
		esDir:   t.TempDir(),
		seedLog: filepath.Join(wt, "seeds.log"),
	}
	srv := fakeES(t, f.esDir)
	f.cfg = &config.Config{
		Connections: config.ConnectionsConfig{Elasticsearch: &config.EsConn{URL: srv.URL}},
		Databases: []config.DatabaseConfig{
			{Engine: "sqlite", NameTemplate: "data/app_{slug}.db", Migrate: &config.Step{Run: sourceMigrate}},
			{
				Engine: "opensearch", KeyPrefix: "idx_{slug}-", DerivedFrom: "sqlite",
				Seed: &config.Step{
					Run: `cp ` + derivedDB + ` "$ES_DIR/${TREEMAN_TARGET_DB}docs" && echo "$TREEMAN_TARGET_DB" >> "$SEED_LOG"` +
						` && test ! -e fail-seed`,
					Env: map[string]string{"ES_DIR": f.esDir, "SEED_LOG": f.seedLog},
				},
			},
		},
	}
	return f
}

func (f *derivedFixture) run(opts RunOptions) ([]Outcome, error) {
	return f.runAs(f.wtID, opts)
}

func (f *derivedFixture) runAs(wtID int64, opts RunOptions) ([]Outcome, error) {
	return RunFiltered(f.ctx, f.cfg, f.wt, slug.Slug{Value: "wtslug", Source: slug.SourceTicket},
		f.st, f.repoID, wtID, nil, opts)
}

// mustRun prepares every entry and returns the derived entry's outcome.
func (f *derivedFixture) mustRun(phase string) Outcome {
	f.t.Helper()
	outs, err := f.run(RunOptions{})
	if err != nil {
		f.t.Fatalf("%s: prepare: %v", phase, err)
	}
	return f.derivedOutcome(phase, outs)
}

func (f *derivedFixture) derivedOutcome(phase string, outs []Outcome) Outcome {
	f.t.Helper()
	for _, o := range outs {
		if o.Engine == "opensearch" {
			return o
		}
	}
	f.t.Fatalf("%s: no outcome for the derived entry in %+v", phase, outs)
	return Outcome{}
}

// index returns an index's content in the fake cluster, "" when absent.
func (f *derivedFixture) index(name string) string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.esDir, name))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func (f *derivedFixture) seeds() int {
	f.t.Helper()
	b, err := os.ReadFile(f.seedLog)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

func (f *derivedFixture) snapshotFingerprints() []string {
	f.t.Helper()
	rows, err := f.st.ListSnapshotsForRepo(f.ctx, f.repoID)
	if err != nil {
		f.t.Fatal(err)
	}
	fps := make([]string, 0, len(rows))
	for _, r := range rows {
		fps = append(fps, r.Fingerprint)
	}
	slices.Sort(fps)
	return fps
}

func (f *derivedFixture) builtAt() string {
	f.t.Helper()
	fp, _, err := f.st.GetTemplateBuilt(f.ctx, f.wtID, derivedPrefix, "opensearch", "")
	if err != nil {
		f.t.Fatal(err)
	}
	return fp
}

// prepareEvents lists the ids of the prepare:start / prepare:end events
// each engine wrote, oldest first.
func (f *derivedFixture) prepareEvents() map[string][]int64 {
	f.t.Helper()
	evs, err := f.st.QueryEvents(f.ctx, store.EventFilter{
		WorktreeID: f.wtID, EventTypes: []string{store.EvtPrepareStart, store.EvtPrepareEnd}, OldestFirst: true,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string][]int64{}
	for _, e := range evs {
		var p struct {
			Engine string `json:"engine"`
		}
		_ = json.Unmarshal([]byte(e.PayloadJSON), &p)
		out[p.Engine] = append(out[p.Engine], e.ID)
	}
	return out
}

// TestDerivedEntryWaitsForItsSource: the derived entry starts only after
// the entry it derives from has finished. The source's migrate sleeps, so
// a derived entry started alongside it would log its first event, and run
// its seed, while the source database does not exist yet.
func TestDerivedEntryWaitsForItsSource(t *testing.T) {
	f := newDerivedFixture(t, `sleep 0.5 && printf template > "$TREEMAN_TARGET_DB"`)
	f.mustRun("first prepare")

	ev := f.prepareEvents()
	src, idx := ev["sqlite"], slices.Concat(ev["elasticsearch"], ev["opensearch"])
	if len(src) == 0 || len(idx) == 0 {
		t.Fatalf("want prepare events from both entries, got %v", ev)
	}
	if lastSrc, firstIdx := slices.Max(src), slices.Min(idx); firstIdx < lastSrc {
		t.Fatalf("the derived entry logged event %d before its source finished (event %d)", firstIdx, lastSrc)
	}
	if got := f.index(derivedIndex); got != "template" {
		t.Fatalf("the seed read %q, want the source as its migrate left it", got)
	}
}

// TestDerivedEntrySkippedWithoutItsSource: a source that fails or is
// skipped leaves the derived entry skipped. It never runs, and only the
// source's own failure fails the run — finalize recovers the entries
// FailedDBIndices names, and that must leave the derived entry's
// indices alone.
func TestDerivedEntrySkippedWithoutItsSource(t *testing.T) {
	t.Run("source failed", func(t *testing.T) {
		f := newDerivedFixture(t, `printf template > "$TREEMAN_TARGET_DB"`)
		indexEvents := func() int {
			ev := f.prepareEvents()
			return len(ev["elasticsearch"]) + len(ev["opensearch"])
		}
		f.mustRun("first prepare")
		ran := indexEvents()
		f.cfg.Databases[0].Migrate = &config.Step{Run: `exit 1`}
		outs, err := f.run(RunOptions{})
		failed := FailedDBIndices(err)
		if !slices.Equal(failed, []int{0}) {
			t.Fatalf("FailedDBIndices = %v, want [0] (err: %v)", failed, err)
		}
		if o := f.derivedOutcome("source failed", outs); !o.Skipped ||
			o.SkipReason != "derived_from sqlite: databases[0] failed" {
			t.Fatalf("want the derived entry skipped, naming its failed source, got %+v", o)
		}
		if n := indexEvents(); n != ran {
			t.Fatalf("the derived entry ran: %d prepare events, want %d", n, ran)
		}
		if f.seeds() != 1 || f.builtAt() != "" {
			t.Fatalf("seeds=%d built-at=%q, want the first prepare's seed only and no built-at", f.seeds(), f.builtAt())
		}
		before := indicesUnder(t, f.esDir, "")
		RecoverDatabases(f.ctx, f.cfg, "wtslug", f.wt, f.repoID, f.wtID, f.st, failed)
		if after := indicesUnder(t, f.esDir, ""); !slices.Equal(after, before) {
			t.Fatalf("recovering the failed entries changed the cluster: %v → %v", before, after)
		}
	})
	t.Run("source skipped", func(t *testing.T) {
		f := newDerivedFixture(t, `printf template > "$TREEMAN_TARGET_DB"`)
		// No connections.postgres: the source is skipped, not failed.
		f.cfg.Databases[0] = config.DatabaseConfig{Engine: "postgres", NameTemplate: "app_{slug}"}
		f.cfg.Databases[1].DerivedFrom = "postgres"
		outs, err := f.run(RunOptions{})
		if err != nil {
			t.Fatalf("a skipped source failed the run: %v", err)
		}
		if o := f.derivedOutcome("source skipped", outs); !o.Skipped ||
			o.SkipReason != "derived_from postgres: databases[0] was skipped (connections.postgres not configured)" {
			t.Fatalf("want the derived entry skipped, naming its skipped source, got %+v", o)
		}
		if n := f.seeds(); n != 0 {
			t.Fatalf("the seed ran %d time(s)", n)
		}
	})
	t.Run("no connections at all", func(t *testing.T) {
		f := newDerivedFixture(t, `true`)
		f.cfg.Connections = config.ConnectionsConfig{}
		f.cfg.Databases[0] = config.DatabaseConfig{Engine: "postgres", NameTemplate: "app_{slug}"}
		f.cfg.Databases[1].DerivedFrom = "postgres"
		outs, err := f.run(RunOptions{})
		if err != nil || len(outs) != 2 || !outs[0].Skipped || !outs[1].Skipped {
			t.Fatalf("want a no-op of two skipped entries, got %+v (err: %v)", outs, err)
		}
	})
}

// server puts names on the server of a prefix-scoped engine — indices on
// the fake OpenSearch, keys on a fake Redis it connects — and returns what
// is left there, sorted.
func (f *derivedFixture) server(engine string, names []string) (left func() []string) {
	f.t.Helper()
	if engine == "redis" {
		url, left := fakeRedis(f.t, names...)
		f.cfg.Connections.Redis = &config.RedisConn{URL: url}
		return left
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(f.esDir, n), nil, 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
	return func() []string { return indicesUnder(f.t, f.esDir, "") }
}

// recoverEvent fails unless recovery wrote exactly one worktree:recover:*
// event, of type event at level, and returns its message.
func (f *derivedFixture) recoverEvent(event, level string) string {
	f.t.Helper()
	evs, err := f.st.QueryEvents(f.ctx, store.EventFilter{
		WorktreeID: f.wtID, EventTypes: []string{store.EvtWorktreeRecoverDrop, store.EvtWorktreeRecoverError},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].EventType != event || evs[0].Level != level {
		f.t.Fatalf("recovery events %+v, want one %s %s", evs, level, event)
	}
	return evs[0].Message
}

// TestRecoverNeverDropsByAnEmptyPrefix: recovering an opensearch or redis
// entry drops what its rendered key_prefix names, as teardown does, and
// refuses with a warning when there is no prefix to drop by. Its
// name_template is empty, and DropMatching("") lists and deletes every
// index on the cluster: another worktree's, the templates, and indices
// treeman never made.
func TestRecoverNeverDropsByAnEmptyPrefix(t *testing.T) {
	cluster := []string{"idx_other-docs", derivedIndex, "tm_0123456789abcdef_docs", "unrelated"}
	keys := []string{"app:other:sess", "app:wtslug:sess", "unrelated"}
	for _, tc := range []struct {
		name, engine, keyPrefix string
		names, left             []string // on the server before and after recovery
		event, level            string   // the one recovery event it writes
	}{
		{
			name: "opensearch key_prefix", engine: "opensearch", keyPrefix: "idx_{slug}-",
			names: cluster, left: []string{"idx_other-docs", "tm_0123456789abcdef_docs", "unrelated"},
			event: store.EvtWorktreeRecoverDrop, level: store.LevelInfo,
		},
		{
			name: "opensearch neither", engine: "opensearch", names: cluster, left: cluster,
			event: store.EvtWorktreeRecoverError, level: store.LevelWarn,
		},
		{
			name: "redis key_prefix", engine: "redis", keyPrefix: "app:{slug}:",
			names: keys, left: []string{"app:other:sess", "unrelated"},
			event: store.EvtWorktreeRecoverDrop, level: store.LevelInfo,
		},
		{
			name: "redis neither", engine: "redis", names: keys, left: keys,
			event: store.EvtWorktreeRecoverError, level: store.LevelWarn,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDerivedFixture(t, `true`)
			left := f.server(tc.engine, tc.names)
			f.cfg.Databases = []config.DatabaseConfig{{Engine: tc.engine, KeyPrefix: tc.keyPrefix}}
			RecoverDatabases(f.ctx, f.cfg, "wtslug", f.wt, f.repoID, f.wtID, f.st, []int{0})
			if got := left(); !slices.Equal(got, tc.left) {
				t.Fatalf("recovery left %v on the server, want %v", got, tc.left)
			}
			f.recoverEvent(tc.event, tc.level)
		})
	}
}

// TestRecoverSparesSiblingWorktrees: the main_worktree overlay renders a
// slug-free key_prefix, which also prefixes every sibling worktree's
// `<prefix>_<slug>_*` indices and keys. Recovering the main worktree drops
// its own and leaves the siblings', as prepare's cold-build drop does. The
// fixture's worktree stands in for the main one.
func TestRecoverSparesSiblingWorktrees(t *testing.T) {
	for _, tc := range []struct {
		engine, keyPrefix string
		names, left       []string // on the server before and after recovery
	}{
		{
			engine: "opensearch", keyPrefix: "kho_",
			names: []string{"kho_docs", "kho_feat_docs", "kho_users", "unrelated"},
			left:  []string{"kho_feat_docs", "unrelated"},
		},
		{
			engine: "redis", keyPrefix: "kho:",
			names: []string{"kho:feat:sess", "kho:sess", "kho:users", "unrelated"},
			left:  []string{"kho:feat:sess", "unrelated"},
		},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			f := newDerivedFixture(t, `true`)
			if _, err := f.st.EnsureWorktree(f.ctx, f.repoID, filepath.Join(f.wt, "feat"), "feat", "feat"); err != nil {
				t.Fatal(err)
			}
			left := f.server(tc.engine, tc.names)
			f.cfg.Databases = []config.DatabaseConfig{{Engine: tc.engine, KeyPrefix: tc.keyPrefix}}
			RecoverDatabases(f.ctx, f.cfg, "wtslug", f.wt, f.repoID, f.wtID, f.st, []int{0})
			if got := left(); !slices.Equal(got, tc.left) {
				t.Fatalf("recovery left %v on the server, want %v", got, tc.left)
			}
			want := fmt.Sprintf("dropped %s* (2)", tc.keyPrefix)
			if msg := f.recoverEvent(store.EvtWorktreeRecoverDrop, store.LevelInfo); !strings.Contains(msg, want) {
				t.Fatalf("recovery event %q, want %q", msg, want)
			}
		})
	}
}

// TestRecoverRefusesWithoutTheSiblingList: a store that cannot list the
// repository's worktrees refuses recovery's drop, so a bare prefix never
// drops unfiltered, sibling worktrees' indices and keys included.
func TestRecoverRefusesWithoutTheSiblingList(t *testing.T) {
	for _, tc := range []struct {
		engine, keyPrefix string
		names             []string
	}{
		{engine: "opensearch", keyPrefix: "kho_", names: []string{"kho_docs", "kho_feat_docs", "unrelated"}},
		{engine: "redis", keyPrefix: "kho:", names: []string{"kho:feat:sess", "kho:sess", "unrelated"}},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			f := newDerivedFixture(t, `true`)
			if _, err := f.st.EnsureWorktree(f.ctx, f.repoID, filepath.Join(f.wt, "feat"), "feat", "feat"); err != nil {
				t.Fatal(err)
			}
			left := f.server(tc.engine, tc.names)
			f.cfg.Databases = []config.DatabaseConfig{{Engine: tc.engine, KeyPrefix: tc.keyPrefix}}
			if err := f.st.Close(); err != nil {
				t.Fatal(err)
			}
			RecoverDatabases(f.ctx, f.cfg, "wtslug", f.wt, f.repoID, f.wtID, f.st, []int{0})
			if got := left(); !slices.Equal(got, tc.names) {
				t.Fatalf("recovery left %v on the server, want %v untouched", got, tc.names)
			}
		})
	}
}

// TestDerivedEntryNeedsItsSourceOutcome: a derived entry prepared without
// its source's outcome in ctx, outside derivedRun.prepare, fails before
// its seed runs. Its key would leave the source out, and the template path
// would snapshot an index seeded from a database it never waited for.
func TestDerivedEntryNeedsItsSourceOutcome(t *testing.T) {
	f := newDerivedFixture(t, `printf template > "$TREEMAN_TARGET_DB"`)
	f.mustRun("first prepare")
	seeds, snaps := f.seeds(), f.snapshotFingerprints()

	tplCtx := template.FromSlug(slug.Slug{Value: "wtslug", Source: slug.SourceTicket})
	_, err := prepareOneEngine(f.ctx, f.cfg, f.cfg.Databases[1], 1, tplCtx, f.wt, f.st, f.repoID, f.wtID, nil)
	if err == nil || !strings.Contains(err.Error(), "derived_from sqlite: prepared without the outcome of its source") {
		t.Fatalf("want an error naming the missing source outcome, got %v", err)
	}
	if got := f.seeds(); got != seeds {
		t.Fatalf("the seed ran: %d runs, want %d", got, seeds)
	}
	if got := f.snapshotFingerprints(); !slices.Equal(got, snaps) {
		t.Fatalf("snapshots changed: %v → %v", snaps, got)
	}
}

// TestDerivedBuiltAtGoesWithItsSourceReset: a run that resets the source
// drops the derived entry's built-at record before the entry runs, so an
// entry that stops short of a build (here at an unreachable cluster) is
// rebuilt by the next prepare. That prepare finds the source left as it
// was, which a surviving record would still match.
func TestDerivedBuiltAtGoesWithItsSourceReset(t *testing.T) {
	f := newDerivedFixture(t, `printf template > "$TREEMAN_TARGET_DB"`)
	srcDB := filepath.Join(f.wt, derivedDB)
	fp := f.mustRun("first prepare").Fingerprint

	// The app wrote to its database, and the index was rebuilt from it.
	if err := os.WriteFile(srcDB, []byte("live"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.esDir, derivedIndex)); err != nil {
		t.Fatal(err)
	}
	f.mustRun("rebuilt in place")
	if got := f.index(derivedIndex); got != "live" {
		t.Fatalf("rebuilt in place: index holds %q, want the live database", got)
	}

	// The source is reset (its database gone, so it restores from its
	// template) while the cluster cannot be reached.
	if err := os.Remove(srcDB); err != nil {
		t.Fatal(err)
	}
	url := f.cfg.Connections.Elasticsearch.URL
	f.cfg.Connections.Elasticsearch = &config.EsConn{URL: "http://127.0.0.1:1"}
	if _, err := f.run(RunOptions{}); !slices.Equal(FailedDBIndices(err), []int{1}) {
		t.Fatalf("cluster unreachable: want the derived entry alone to fail, got %v", err)
	}
	if got := f.builtAt(); got != "" {
		t.Fatalf("cluster unreachable: the derived entry kept built-at %q through its source's reset", got)
	}

	f.cfg.Connections.Elasticsearch = &config.EsConn{URL: url}
	o := f.mustRun("cluster back")
	if o.Reused || o.CacheHit || o.Fingerprint != fp {
		t.Fatalf("cluster back: want a rebuild in place at %s, got %+v", fp, o)
	}
	if got := f.index(derivedIndex); got != "template" {
		t.Fatalf("cluster back: index holds %q, want the source as it stands", got)
	}
}

// TestDerivedDropsOnlyItsOwnBuiltAt: dropping the derived entry's built-at
// record leaves another engine's record under the same name alone — the
// one a source keeps when its name renders like the entry's key_prefix.
func TestDerivedDropsOnlyItsOwnBuiltAt(t *testing.T) {
	f := newDerivedFixture(t, `printf template > "$TREEMAN_TARGET_DB"`)
	f.mustRun("first prepare")
	if err := f.st.SetTemplateBuilt(f.ctx, f.wtID, derivedPrefix, "postgres", "", "source-fp"); err != nil {
		t.Fatal(err)
	}
	kept := func(phase string) {
		t.Helper()
		fp, ok, err := f.st.GetTemplateBuilt(f.ctx, f.wtID, derivedPrefix, "postgres", "")
		if err != nil || !ok || fp != "source-fp" {
			t.Fatalf("%s: the postgres built-at under %s is %q (present %t, err %v), want it kept",
				phase, derivedPrefix, fp, ok, err)
		}
	}

	// The source is reset, so the derived entry drops its record and
	// takes the template path.
	if err := os.Remove(filepath.Join(f.wt, derivedDB)); err != nil {
		t.Fatal(err)
	}
	f.mustRun("source reset")
	kept("source reset")

	// The index is gone, so the derived entry drops its record and is
	// rebuilt in place.
	if err := os.Remove(filepath.Join(f.esDir, derivedIndex)); err != nil {
		t.Fatal(err)
	}
	if o := f.mustRun("rebuilt in place"); o.CacheHit || o.Reused {
		t.Fatalf("rebuilt in place: want a rebuild, got %+v", o)
	}
	kept("rebuilt in place")
}

// TestDerivedInspectFingerprint: InspectFingerprint folds a derived
// entry's source fingerprint only when ctx carries the source's outcome;
// without it, the report says the entry is derived and looks up no
// snapshot.
func TestDerivedInspectFingerprint(t *testing.T) {
	f := newDerivedFixture(t, `printf template > "$TREEMAN_TARGET_DB"`)
	outs, err := f.run(RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	src, idx := outs[0], f.derivedOutcome("prepare", outs)
	d := f.cfg.Databases[1]

	rep := InspectFingerprint(f.ctx, f.st, d, f.wt, derivedPrefix, "8.15.0")
	if rep.DerivedFrom != "sqlite" || rep.CacheHitAvailable || rep.CachedSnapshot != nil {
		t.Fatalf("without the source: want derived_from set and no snapshot lookup, got %+v", rep)
	}
	rep = InspectFingerprint(withDerivedSource(f.ctx, src), f.st, d, f.wt, derivedPrefix, "8.15.0")
	if rep.DerivedFrom != "" || rep.Fingerprint != idx.Fingerprint || !rep.CacheHitAvailable {
		t.Fatalf("with the source: want prepare's fingerprint %s and its snapshot, got %+v", idx.Fingerprint, rep)
	}
}

// TestDerivedKeyFoldsSourceFingerprint: the source's fingerprint is part
// of a derived entry's key, and of no other entry's.
func TestDerivedKeyFoldsSourceFingerprint(t *testing.T) {
	f := newDerivedFixture(t, `true`)
	d := f.cfg.Databases[1]
	key := func(ctx context.Context, d config.DatabaseConfig) string {
		k, _ := computeKeyAndVectors(ctx, f.st, d, f.wt, "8.15.0")
		return k.Fingerprint()
	}
	fromA := withDerivedSource(f.ctx, Outcome{Fingerprint: "source-a"})
	fromB := withDerivedSource(f.ctx, Outcome{Fingerprint: "source-b"})
	if key(fromA, d) == key(fromB, d) {
		t.Fatal("a different source fingerprint must move the derived key")
	}
	if key(fromA, d) != key(withDerivedSource(f.ctx, Outcome{Fingerprint: "source-a"}), d) {
		t.Fatal("the same source fingerprint must give the same derived key")
	}
	if key(fromA, d) == key(f.ctx, d) {
		t.Fatal("the derived key must differ from the key without a source")
	}
	plain := d
	plain.DerivedFrom = ""
	if key(fromA, plain) != key(f.ctx, plain) {
		t.Fatal("an entry without derived_from must not fold a source fingerprint")
	}
}

// TestDerivedEntryFollowsItsSource walks one worktree through the states
// a derived entry meets, in order: its source rebuilt (template path), left
// as it was (nothing runs), left as it was while the entry's own namespace
// is gone (rebuilt in place, no snapshot), reset to template state (back to
// the template, though the entry's own built-at record still matched), and
// rebuilt at a new fingerprint (a new derived key and template).
func TestDerivedEntryFollowsItsSource(t *testing.T) {
	f := newDerivedFixture(t, `printf template > "$TREEMAN_TARGET_DB"`)
	srcDB := filepath.Join(f.wt, derivedDB)

	// 1. The source cold-builds, so the derived entry takes the template
	// path: no template yet → drop, seed against the source, snapshot.
	o := f.mustRun("source built")
	fp := o.Fingerprint
	tmplIndex := "tm_" + fp[:16] + "_docs"
	if o.CacheHit || o.Reused || o.TemplateName == "" {
		t.Fatalf("source built: want a cold build that records a template, got %+v", o)
	}
	if got := f.index(derivedIndex); got != "template" {
		t.Fatalf("source built: index holds %q, want the source's template state", got)
	}
	if got := f.index(tmplIndex); got != "template" {
		t.Fatalf("source built: template index holds %q, want the snapshot of the seeded index", got)
	}
	if f.seeds() != 1 || f.builtAt() != fp {
		t.Fatalf("source built: seeds=%d built-at=%q, want 1 and %q", f.seeds(), f.builtAt(), fp)
	}
	snaps := f.snapshotFingerprints()
	if !slices.Contains(snaps, fp) || len(snaps) != 2 {
		t.Fatalf("source built: snapshots %v, want the source's and %s", snaps, fp)
	}

	// 2. Nothing changed: the source is left as it was, and the derived
	// entry was built at this fingerprint and still exists — nothing runs.
	o = f.mustRun("source reused")
	if !o.Reused || !o.CacheHit || o.Fingerprint != fp {
		t.Fatalf("source reused: want the entry left as it was at %s, got %+v", fp, o)
	}
	if f.seeds() != 1 {
		t.Fatalf("source reused: the seed ran again (%d runs)", f.seeds())
	}

	// 3. The app wrote to its database and the index was lost. The source
	// is still left as it was, so the index is rebuilt in place from the
	// database as it stands — and that state is not snapshotted.
	if err := os.WriteFile(srcDB, []byte("live"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.esDir, derivedIndex)); err != nil {
		t.Fatal(err)
	}
	o = f.mustRun("rebuilt in place")
	if o.CacheHit || o.Reused || o.TemplateName != "" || o.Fingerprint != fp {
		t.Fatalf("rebuilt in place: want an uncached rebuild at %s with no template, got %+v", fp, o)
	}
	if got := f.index(derivedIndex); got != "live" {
		t.Fatalf("rebuilt in place: index holds %q, want the live database", got)
	}
	if got := f.index(tmplIndex); got != "template" {
		t.Fatalf("rebuilt in place: the template now holds %q — the live state was snapshotted", got)
	}
	if got := f.snapshotFingerprints(); !slices.Equal(got, snaps) {
		t.Fatalf("rebuilt in place: snapshots %v, want them unchanged (%v)", got, snaps)
	}
	if f.seeds() != 2 || f.builtAt() != fp {
		t.Fatalf("rebuilt in place: seeds=%d built-at=%q, want 2 and %q", f.seeds(), f.builtAt(), fp)
	}

	// 4. The source database is reset: gone, so it restores from its
	// template. The index's own built-at record still matches and it still
	// exists, yet it holds the live rows — it must come back from the
	// template too, without a seed.
	if err := os.Remove(srcDB); err != nil {
		t.Fatal(err)
	}
	o = f.mustRun("source reset")
	if !o.CacheHit || o.Reused || o.Fingerprint != fp {
		t.Fatalf("source reset: want a restore from the template at %s, got %+v", fp, o)
	}
	if got := f.index(derivedIndex); got != "template" {
		t.Fatalf("source reset: index holds %q, want the template state", got)
	}
	if f.seeds() != 2 {
		t.Fatalf("source reset: the seed ran (%d runs), want a restore", f.seeds())
	}

	// 5. The source's own inputs change: its fingerprint moves, so the
	// derived key moves with it and a new template is built from the
	// rebuilt source. The old template stays cached.
	f.cfg.Databases[0].Migrate = &config.Step{Run: `printf template2 > "$TREEMAN_TARGET_DB"`}
	o = f.mustRun("source rebuilt at a new fingerprint")
	if o.Fingerprint == fp || o.CacheHit {
		t.Fatalf("new source fingerprint: want a cold build at a new key, got %+v", o)
	}
	if got := f.index("tm_" + o.Fingerprint[:16] + "_docs"); got != "template2" {
		t.Fatalf("new source fingerprint: new template holds %q, want the rebuilt source", got)
	}
	if got := f.index(tmplIndex); got != "template" {
		t.Fatalf("new source fingerprint: the previous template holds %q, want it kept", got)
	}
	if f.seeds() != 3 {
		t.Fatalf("new source fingerprint: seeds=%d, want 3", f.seeds())
	}
}

// TestDerivedPresenceIgnoresSiblings: under the main worktree's bare
// prefix a sibling worktree's indices match too, so they must not count as
// this worktree's index being present — a lost index is rebuilt in place,
// and the sibling's is left alone.
func TestDerivedPresenceIgnoresSiblings(t *testing.T) {
	f := newDerivedFixture(t, `printf template > "$TREEMAN_TARGET_DB"`)
	f.cfg.Databases[1].KeyPrefix = "idx_"
	if _, err := f.st.EnsureWorktree(f.ctx, f.repoID, filepath.Join(f.wt, "feat"), "feat", "feat"); err != nil {
		t.Fatal(err)
	}
	f.mustRun("built")
	if got := f.index("idx_docs"); got != "template" {
		t.Fatalf("built: index holds %q, want the template state", got)
	}
	sibling := filepath.Join(f.esDir, "idx_feat_docs")
	if err := os.WriteFile(sibling, []byte("sibling"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.esDir, "idx_docs")); err != nil {
		t.Fatal(err)
	}
	o := f.mustRun("own index lost, a sibling's present")
	if o.Reused || o.CacheHit {
		t.Fatalf("want the lost index rebuilt in place, got %+v", o)
	}
	if f.seeds() != 2 {
		t.Fatalf("seeds=%d, want 2: the sibling's index was taken for this worktree's", f.seeds())
	}
	if got := f.index("idx_docs"); got != "template" {
		t.Fatalf("rebuilt: index holds %q, want the database's state", got)
	}
	if got := f.index("idx_feat_docs"); got != "sibling" {
		t.Fatalf("the sibling's index holds %q, want it untouched", got)
	}
}

// TestDerivedRebuildFailureLeavesNoBuiltAt: an in-place rebuild that fails
// after writing must not leave the earlier built-at record vouching for
// what it wrote, or the next prepare would keep it.
func TestDerivedRebuildFailureLeavesNoBuiltAt(t *testing.T) {
	f := newDerivedFixture(t, `printf template > "$TREEMAN_TARGET_DB"`)
	fp := f.mustRun("first prepare").Fingerprint

	// The index is lost; the seed rebuilding it writes it, then fails.
	if err := os.Remove(filepath.Join(f.esDir, derivedIndex)); err != nil {
		t.Fatal(err)
	}
	failSeed := filepath.Join(f.wt, "fail-seed")
	if err := os.WriteFile(failSeed, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := f.run(RunOptions{})
	if got := FailedDBIndices(err); !slices.Equal(got, []int{1}) {
		t.Fatalf("FailedDBIndices = %v, want [1] (err: %v)", got, err)
	}
	if f.index(derivedIndex) == "" {
		t.Fatal("the failing seed did not write the index first — the test proves nothing")
	}
	if got := f.builtAt(); got != "" {
		t.Fatalf("a failed rebuild left built-at %q", got)
	}

	if err := os.Remove(failSeed); err != nil {
		t.Fatal(err)
	}
	o := f.mustRun("after the failed rebuild")
	if o.Reused || o.CacheHit || o.Fingerprint != fp {
		t.Fatalf("after the failed rebuild: want a rebuild in place at %s, got %+v", fp, o)
	}
	if f.seeds() != 3 || f.builtAt() != fp {
		t.Fatalf("after the failed rebuild: seeds=%d built-at=%q, want 3 and %q", f.seeds(), f.builtAt(), fp)
	}
}

// TestDerivedEntryNeverBuildsIncrementally: the incremental path restores
// an ancestor template and skips the seed, so a derived entry whose inputs
// grew by a file must still seed against its rebuilt source.
func TestDerivedEntryNeverBuildsIncrementally(t *testing.T) {
	f := newDerivedFixture(t, `printf template > "$TREEMAN_TARGET_DB"`)
	mappings := filepath.Join(f.wt, "mappings")
	if err := os.MkdirAll(mappings, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mappings, "a.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.cfg.Databases[1].Inputs = []config.Input{{Glob: "mappings/*.json"}}
	f.mustRun("first prepare")

	// One more input file — the earlier template is now a strict-prefix
	// ancestor — and a rebuilt source.
	if err := os.WriteFile(filepath.Join(mappings, "b.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.cfg.Databases[0].Migrate = &config.Step{Run: `printf template2 > "$TREEMAN_TARGET_DB"`}
	o := f.mustRun("inputs grew")
	if o.IncrementalBase != "" {
		t.Fatalf("the derived entry built incrementally on %s", o.IncrementalBase)
	}
	if got := f.index(derivedIndex); got != "template2" {
		t.Fatalf("index holds %q, want the rebuilt source", got)
	}
	if f.seeds() != 2 {
		t.Fatalf("seeds=%d, want the seed to run on both builds", f.seeds())
	}
}

// TestDerivedFilteredRun: a filtered run of a source also runs the entries
// derived from it; a derived entry run alone takes its source as left as
// it was, at the fingerprint this worktree last built it at.
func TestDerivedFilteredRun(t *testing.T) {
	f := newDerivedFixture(t, `printf template > "$TREEMAN_TARGET_DB"`)
	fp := f.mustRun("full prepare").Fingerprint

	outs, err := f.run(RunOptions{FilterDBs: true, OnlyDBIndex: 0})
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 2 {
		t.Fatalf("source selected: want the source and its derived entry, got %+v", outs)
	}

	before := len(f.prepareEvents()["sqlite"])
	outs, err = f.run(RunOptions{FilterDBs: true, OnlyDBIndex: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 1 {
		t.Fatalf("derived entry selected: want it alone, got %+v", outs)
	}
	if o := outs[0]; o.Fingerprint != fp || !o.Reused {
		t.Fatalf("derived entry selected: want it left as it was at %s, got %+v", fp, o)
	}
	if after := len(f.prepareEvents()["sqlite"]); after != before {
		t.Fatalf("derived entry selected: its source ran (%d → %d prepare events)", before, after)
	}

	other, err := f.st.EnsureWorktree(f.ctx, f.repoID, filepath.Join(f.wt, "other"), "other", "develop")
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.runAs(other, RunOptions{FilterDBs: true, OnlyDBIndex: 1})
	if err == nil || !strings.Contains(err.Error(), "databases[0] has not been prepared in this worktree") {
		t.Fatalf("derived entry alone, source never built: want an error naming the source, got %v", err)
	}
}
