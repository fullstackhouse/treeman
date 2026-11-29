package prepare

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/engineconn"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
)

// RecoverStaleWorktree resets the per-worktree primary namespace for
// every declared database so the next prepare can re-run end-to-end on
// a clean slate. Called by the daemon's stale-finalize sweep when a
// previous prepare was killed mid-flight (daemon restart, crash) and
// left engine state half-applied — most commonly half-applied
// migrations on the active DB, which would trip the rerun with
// duplicate-column / table-exists errors.
//
// Per engine, the recovery action depends on the database mode:
//
//   - test-clone (no branch_scoped) → drop the per-worktree source DB
//     plus every test-clone the slug owns. The next prepare's cold-
//     build path drops + recreates them anyway, but doing it here
//     means stale-finalize is observably recovered before the user
//     ever reruns.
//
//   - branch_scoped → drop the ACTIVE namespace WITHOUT the usual
//     pre-teardown Capture. The capture would clobber the durable
//     per-branch copy (which by definition holds pre-migration data,
//     the only clean recovery source) with the partially-migrated
//     active. The durable copy is left intact; the next prepare's
//     runBranchScoped sees !exists and re-fills from durable(branch).
//
//   - s3 (either mode) → nothing. Object stores have no migrations to
//     half-apply, and their contents are unrebuildable (#22).
//
// Errors per-engine are emitted as `wt_recovery_error` events at warn
// level and otherwise swallowed: a missing engine connection or a
// dropped server shouldn't block recovery of the others.
func RecoverStaleWorktree(
	ctx context.Context,
	cfg *config.Config,
	sl string,
	worktreePath string,
	repoID, worktreeID int64,
	st *store.Store,
) {
	RecoverDatabases(ctx, cfg, sl, worktreePath, repoID, worktreeID, st, nil)
}

// RecoverDatabases is RecoverStaleWorktree restricted to the
// cfg.Databases indices in `only` (nil = every database). A finalize
// whose prepare failed on some databases recovers just those: the
// others completed, and dropping them would leave e.g. a healthy
// testing DB missing until the next successful finalize (#119).
func RecoverDatabases(
	ctx context.Context,
	cfg *config.Config,
	sl string,
	worktreePath string,
	repoID, worktreeID int64,
	st *store.Store,
	only []int,
) {
	if st == nil || cfg == nil {
		return
	}
	tplCtx := template.FromSlug(slug.Slug{Value: sl, Source: slug.SourceTicket})
	for i, d := range cfg.Databases {
		if only != nil && !slices.Contains(only, i) {
			continue
		}
		if d.BranchScoped {
			if err := recoverBranchScoped(ctx, cfg, d, worktreePath, repoID, worktreeID, st); err != nil {
				_ = st.WriteEvent(ctx, store.LevelWarn, store.EvtWorktreeRecoverError,
					fmt.Sprintf("engine=%s branch_scoped: %v", d.Engine, err),
					repoID, worktreeID, "", 0, map[string]string{
						"engine": d.Engine,
						"mode":   "branch_scoped",
						"error":  err.Error(),
					})
			}
			continue
		}
		name, err := recoverTestClone(ctx, cfg, d, tplCtx, repoID, worktreeID, st)
		if err != nil {
			_ = st.WriteEvent(ctx, store.LevelWarn, store.EvtWorktreeRecoverError,
				fmt.Sprintf("engine=%s: %v", d.Engine, err),
				repoID, worktreeID, "", 0, map[string]string{
					"engine": d.Engine,
					"error":  err.Error(),
				})
		}
		// The namespaces this worktree's template-path databases were built
		// into are gone now — drop their built-at fingerprints so the next
		// prepare restores instead of trusting the skip gate. A filtered
		// recovery clears only the dropped database's fingerprint.
		if only == nil {
			_ = st.ClearTemplateBuiltForWorktree(ctx, worktreeID)
		} else if name != "" {
			_ = st.ClearTemplateBuiltForKey(ctx, worktreeID, name)
		}
	}
}

// recoverTestClone drops the per-worktree source DB (and its
// fingerprint-keyed test-clone family) so the next prepare cold-builds
// it fresh. Goes through engineconn.Connect + Conn.DropMatching — one
// registry-driven path for every family (#47): a driver registered in
// the engineconn registry gets recovery for free.
func recoverTestClone(
	ctx context.Context,
	cfg *config.Config,
	d config.DatabaseConfig,
	tplCtx template.Context,
	repoID, worktreeID int64,
	st *store.Store,
) (string, error) {
	fam, _ := engine.Canonical(d.Engine)
	conn, configured, err := engineconn.Connect(ctx, cfg, fam, d.Connection)
	if err != nil {
		return "", err
	}
	if !configured {
		// No connection block: nothing to drop, same as before.
		return "", nil
	}
	defer func() { _ = conn.Close() }()
	// An index or key family is named by its key_prefix, as in prepare and
	// teardown; its name_template is empty. S3 keeps the empty
	// name_template, so its buckets, whose objects treeman cannot rebuild
	// (#22), are never dropped here. Whatever the engine, an empty name is
	// refused, not dropped by: DropMatching("") matches every namespace on
	// the server (FSH P5).
	tmpl := d.NameTemplate
	if fam == engine.FamilyES || fam == engine.FamilyRedis {
		tmpl = d.KeyPrefix
	}
	name, err := template.Render(tmpl, tplCtx)
	if err != nil {
		return "", err
	}
	if name == "" {
		return "", errors.New("refusing to drop by an empty prefix")
	}
	// The main_worktree overlay renders a bare prefix, which also matches
	// every sibling worktree's `<prefix>_<slug>_*`, so a family that can
	// filter spares what a sibling's slug owns, as prepare's cold-build
	// drop does (FSH P5).
	drop := conn.DropMatching
	if f, ok := conn.(engineconn.FilteredDropper); ok {
		// Recovery runs on the failure path, where a struggling store is
		// likelier: a sibling list it cannot read refuses the drop rather
		// than dropping unfiltered (FSH P5).
		slugs, err := recoverySiblingSlugs(ctx, st, repoID, worktreeID)
		if err != nil {
			return name, fmt.Errorf("refusing to drop %s* without the sibling filter: %w", name, err)
		}
		keep := siblingKeep(slugs)
		drop = func(ctx context.Context, n string) (int, error) { return f.DropMatchingFiltered(ctx, n, keep) }
	}
	dropped, err := drop(ctx, name)
	if err != nil {
		return name, err
	}
	emitRecoveryDrop(ctx, st, repoID, worktreeID, d.Engine, name, dropped)
	return name, nil
}

func recoverBranchScoped(
	ctx context.Context,
	cfg *config.Config,
	d config.DatabaseConfig,
	worktreePath string,
	repoID, worktreeID int64,
	st *store.Store,
) error {
	scope, _, ok := branchScopeFor(d.Engine)
	if !ok {
		return nil
	}
	// S3 is exempt, same as the test-clone arm above. Recovery exists to
	// clear half-applied migrations — and validate.go rejects `dump:`,
	// `migrate:`, `seed:` and `test_clones:` for object stores, so an s3
	// bucket has no half-applied state to clear. What it does have is
	// objects treeman cannot rebuild (they arrive via hooks or the user),
	// and for the main worktree the active bucket IS the developer's live
	// overlay bucket. Dropping it on an unrelated failure — a wedged
	// prepare the watchdog cancels, a daemon restart, a
	// create-after-engines hook exit — is silent data loss (#22). A
	// partially copied bucket from an interrupted branch swap is the
	// lesser evil, and `treeman db reset --engine s3` still re-seeds it
	// when the user explicitly asks for that.
	if fam, _ := engine.Canonical(d.Engine); fam == engine.FamilyS3 {
		return nil
	}
	active, err := activeNamespace(d, scope, worktreePath)
	if err != nil {
		return err
	}
	eng, closeEng, cerr := connectBranchEngine(
		ctx,
		cfg,
		d.Engine,
		d.Connection,
		siblingSlugs(ctx, st, repoID, worktreeID),
		d.PhysicalCloneMinBytes,
	)
	if cerr != nil {
		return cerr
	}
	if eng == nil {
		return nil
	}
	defer closeEng()

	exists, err := eng.drv.Exists(ctx, active)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if err := eng.drv.Drop(ctx, active); err != nil {
		return err
	}
	// A failed clear matters: the marker says `active` still exists, so
	// the next prepare would skip its rebuild against a dropped DB.
	if err := st.ClearActiveBranch(ctx, worktreeID, active); err != nil {
		slog.Warn("recover: clear active-branch marker (next prepare may skip rebuild)",
			"active", active, "err", err)
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeRecoverDrop,
		fmt.Sprintf("%s: dropped active %s (branch_scoped; durable kept)", d.Engine, active),
		repoID, worktreeID, "", 0, map[string]string{
			"engine": d.Engine,
			"mode":   "branch_scoped",
			"active": active,
		})
	return nil
}

func emitRecoveryDrop(ctx context.Context, st *store.Store, repoID, worktreeID int64, eng, target string, count int) {
	if st == nil {
		return
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeRecoverDrop,
		fmt.Sprintf("%s: dropped %s* (%d)", eng, target, count),
		repoID, worktreeID, "", 0, map[string]any{
			"engine": eng,
			"target": target,
			"count":  count,
		})
}

// recoverySiblingSlugs is siblingSlugs with the store's error kept: prepare's
// cold-build drop treats an unreadable list as no siblings, which recovery's
// unfiltered fallback must not (FSH P5).
func recoverySiblingSlugs(ctx context.Context, st *store.Store, repoID, selfWtID int64) ([]string, error) {
	rows, err := st.ListWorktreesForRepo(ctx, repoID)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, w := range rows {
		if w.ID == selfWtID || w.Slug == "" || w.Deleted {
			continue
		}
		out = append(out, w.Slug)
	}
	return out, nil
}
