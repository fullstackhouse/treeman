package prepare

// FSH patch P5 (FORK.md): derived entries — `databases[].derived_from`.
// An entry whose seed builds its content from another entry's database
// (a search index over the app's tables) prepares after that entry, keys
// its template on that entry's fingerprint, and is rebuilt from the
// database as it stands, without a snapshot, when that database was left
// as it was.

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	dbfile "github.com/stubbedev/treeman/internal/db/filedb"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
)

// derivedFromHashKey is the snapshot-key input carrying a derived
// entry's source fingerprint (see keyFromWalks).
const derivedFromHashKey = "__derived_from__"

// derivedSourceKey carries a derived entry's source outcome through the
// context, the way probeCacheKey carries the probe cache: keyFromWalks
// and prepareES read it without widening their parameter lists.
type derivedSourceKey struct{}

func withDerivedSource(ctx context.Context, src Outcome) context.Context {
	return context.WithValue(ctx, derivedSourceKey{}, src)
}

// derivedSource returns the outcome of the entry the database being
// prepared derives from; ok=false outside a derived entry's prepare.
func derivedSource(ctx context.Context) (Outcome, bool) {
	src, ok := ctx.Value(derivedSourceKey{}).(Outcome)
	return src, ok
}

// derivedRun orders the entries of one RunFiltered call: a derived entry
// waits until the entry it derives from has finished and is handed that
// entry's outcome. DerivedFromIndex only resolves to an earlier entry, so
// no wait can cycle.
type derivedRun struct {
	cfg          *config.Config
	opts         RunOptions
	tplCtx       template.Context
	worktreePath string
	st           *store.Store
	repoID       int64
	worktreeID   int64

	source []int           // per entry: the entry it derives from, -1 for none
	done   []chan struct{} // per entry: closed once its prepare returned
	outs   []Outcome       // per entry: its outcome, read after done
	failed []bool          // per entry: its prepare returned an error
}

func newDerivedRun(
	cfg *config.Config,
	opts RunOptions,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
) *derivedRun {
	n := len(cfg.Databases)
	r := &derivedRun{
		cfg: cfg, opts: opts, tplCtx: tplCtx, worktreePath: worktreePath,
		st: st, repoID: repoID, worktreeID: worktreeID,
		source: make([]int, n),
		done:   make([]chan struct{}, n),
		outs:   make([]Outcome, n),
		failed: make([]bool, n),
	}
	for i := range n {
		r.source[i] = cfg.DerivedFromIndex(i)
		r.done[i] = make(chan struct{})
	}
	return r
}

// selected reports whether entry i runs in this call. A filtered run
// also runs the entries derived from the selected one: rebuilding a
// source changes what they were built from.
func (r *derivedRun) selected(i int) bool {
	if !r.opts.FilterDBs {
		return true
	}
	return i == r.opts.OnlyDBIndex || (r.source[i] >= 0 && r.source[i] == r.opts.OnlyDBIndex)
}

// prepare runs entry i through fn. A derived entry first waits for its
// source and gets the source's outcome in ctx.
//
// Unless the source was left as it was, the derived entry's built-at
// record is dropped before anything else runs: what the entry holds was
// read from the source before this run, and a prepare that stops short
// of a build (cluster unreachable, cancelled) must not leave the record
// that would keep it next time. A source that failed or was skipped
// leaves the entry skipped: it never runs, so the source's error is the
// run's only one, and finalize's recovery of the failed entries never
// reaches a namespace this run did not touch.
func (r *derivedRun) prepare(
	ctx context.Context,
	i int,
	fn func(context.Context) (Outcome, error),
) (out Outcome, err error) {
	defer func() {
		r.outs[i], r.failed[i] = out, err != nil
		close(r.done[i])
	}()
	d := r.cfg.Databases[i]
	if d.DerivedFrom == "" {
		return fn(ctx)
	}
	src, skip, err := r.sourceOutcome(ctx, i)
	if err != nil {
		return Outcome{}, err
	}
	key, err := r.entryKey(i)
	if err != nil {
		return Outcome{}, fmt.Errorf("derived_from %s: databases[%d]: %w", d.DerivedFrom, i, err)
	}
	if !src.Reused {
		// Uncancellable: a run cancelled just after its source reset must
		// still drop the record, or the next prepare keeps the old index.
		if err := dropBuiltAt(context.WithoutCancel(ctx), r.st, r.worktreeID, key, d); err != nil {
			return Outcome{}, err
		}
	}
	if skip != "" {
		return emitPrepareSkipped(ctx, r.st, r.repoID, r.worktreeID, d.Engine, key, skip), nil
	}
	return fn(withDerivedSource(ctx, src))
}

// sourceOutcome is the outcome of the entry databases[i] derives from:
// the source's own once it has finished when this call runs it, else
// builtSource's stand-in. skip names the source when it failed or was
// skipped.
func (r *derivedRun) sourceOutcome(ctx context.Context, i int) (src Outcome, skip string, err error) {
	from := r.cfg.Databases[i].DerivedFrom
	s := r.source[i]
	if s < 0 {
		return Outcome{}, "", fmt.Errorf("derived_from %s: no single earlier databases[] entry has that engine family", from)
	}
	if !r.selected(s) {
		src, err = r.builtSource(ctx, from, s)
		return src, "", err
	}
	<-r.done[s]
	src = r.outs[s]
	switch {
	case r.failed[s]:
		return Outcome{}, fmt.Sprintf("derived_from %s: databases[%d] failed", from, s), nil
	case src.Skipped:
		return Outcome{}, fmt.Sprintf("derived_from %s: databases[%d] was skipped (%s)", from, s, src.SkipReason), nil
	case src.Fingerprint == "":
		return Outcome{}, "", fmt.Errorf("derived_from %s: databases[%d] has no template fingerprint to derive from", from, s)
	}
	return src, "", nil
}

// builtSource stands in for a source this call does not run (the watcher
// re-preparing the derived entry alone): the source is left as it was, at
// the fingerprint this worktree last built it at.
func (r *derivedRun) builtSource(ctx context.Context, from string, s int) (Outcome, error) {
	d := r.cfg.Databases[s]
	name, err := r.entryKey(s)
	if err != nil {
		return Outcome{}, fmt.Errorf("derived_from %s: databases[%d]: %w", from, s, err)
	}
	fp, ok, err := r.st.GetTemplateBuilt(ctx, r.worktreeID, name, d.Engine, d.Connection)
	if err != nil {
		return Outcome{}, fmt.Errorf("derived_from %s: databases[%d]: %w", from, s, err)
	}
	if !ok || fp == "" {
		return Outcome{}, fmt.Errorf("derived_from %s: databases[%d] has not been prepared in this worktree", from, s)
	}
	return Outcome{Engine: d.Engine, SourceDB: name, Fingerprint: fp, CacheHit: true, Reused: true}, nil
}

// entryKey renders the name databases[i]'s built-at record is kept
// under, as its prepare renders it: the key_prefix of a prefix-scoped
// family, otherwise the name_template, which the file family resolves
// to a path.
func (r *derivedRun) entryKey(i int) (string, error) {
	d := r.cfg.Databases[i]
	fam, _ := engine.Canonical(d.Engine)
	tmpl := d.NameTemplate
	if fam.Scope() == engine.ScopePrefix {
		tmpl = d.KeyPrefix
	}
	name, err := template.Render(tmpl, r.tplCtx)
	if err != nil || fam != engine.FamilyFile {
		return name, err
	}
	return dbfile.SourcePathFor(r.cfg, d.Connection, r.worktreePath, name)
}

// dropBuiltAt drops this worktree's built-at record of derived entry d,
// kept under key, so no gate vouches for what the entry held before. It
// writes an empty fingerprint, which no key matches, over the entry's own
// row only (engine and connection included): ClearTemplateBuiltForKey
// would delete every engine's row under that name, the source's among
// them when the two names render alike.
func dropBuiltAt(ctx context.Context, st *store.Store, worktreeID int64, key string, d config.DatabaseConfig) error {
	fp, ok, err := st.GetTemplateBuilt(ctx, worktreeID, key, d.Engine, d.Connection)
	if err == nil && ok && fp != "" {
		err = st.SetTemplateBuilt(ctx, worktreeID, key, d.Engine, d.Connection, "")
	}
	if err != nil {
		return fmt.Errorf("derived_from %s: drop built-at of %s: %w", d.DerivedFrom, key, err)
	}
	return nil
}

// settleDerived decides a derived entry's build when its source was left
// as it was (Outcome.Reused): the entry is left as it is when this
// worktree built it at this fingerprint and it still exists; otherwise
// `rebuild` rebuilds it in place from the database as it stands, and no
// snapshot is taken — that database may hold rows its template does not.
// The built-at record is dropped first, so a rebuild that fails leaves
// none vouching for what it half-wrote; the rebuild's outcome carries the
// fingerprint, so RunFiltered records the entry as built at it.
//
// done=false sends an entry whose source was just rebuilt at template
// state down the caller's template path (derivedRun.prepare has dropped
// its built-at record already).
//
// ctx must carry the source's outcome, which only derivedRun.prepare puts
// there. Without it the entry fails: the template path would key it on
// its own inputs alone and snapshot what the seed read from a database
// it never waited for.
func settleDerived(
	ctx context.Context,
	st *store.Store,
	d config.DatabaseConfig,
	repoID, worktreeID int64,
	target string,
	key snapshot.Key,
	exists func(context.Context, string) (bool, error),
	rebuild func(context.Context) error,
	started time.Time,
) (Outcome, bool, error) {
	src, ok := derivedSource(ctx)
	if !ok {
		return Outcome{}, true, fmt.Errorf("derived_from %s: prepared without the outcome of its source", d.DerivedFrom)
	}
	if !src.Reused {
		return Outcome{}, false, nil
	}
	out := Outcome{Engine: d.Engine, SourceDB: target, Fingerprint: key.Fingerprint()}
	how := "reused"
	if templateBuiltTargets(ctx, st, exists, worktreeID, target, d.Engine, d.Connection, nil, key.Fingerprint()) {
		out.CacheHit, out.Reused = true, true
	} else {
		if err := dropBuiltAt(context.WithoutCancel(ctx), st, worktreeID, target, d); err != nil {
			return Outcome{}, true, err
		}
		if err := rebuild(ctx); err != nil {
			return Outcome{}, true, err
		}
		how = "rebuilt_in_place"
	}
	ms := time.Since(started).Milliseconds()
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd,
		fmt.Sprintf("derived %s duration=%dms", how, ms),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":       d.Engine,
			"source_db":    target,
			"fingerprint":  key.Fingerprint(),
			"derived_from": d.DerivedFrom,
			"derived":      how,
			"cache_hit":    strconv.FormatBool(out.CacheHit),
			"duration_ms":  strconv.FormatInt(ms, 10),
		})
	return out, true, nil
}
