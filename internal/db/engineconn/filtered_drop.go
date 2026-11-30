package engineconn

// FSH patch P5 (FORK.md): recovery drops a prefix-scoped entry with the
// sibling-worktree filter prepare's cold build applies.

import "context"

// FilteredDropper is the optional capability of DropMatching restricted
// to the matched names `keep` returns true for; a nil keep drops every
// match. The prefix-scoped families with a keep-aware driver drop
// (Elasticsearch / OpenSearch indices, Redis keys) implement it: on the
// main worktree their bare prefix also prefixes every sibling worktree's
// `<prefix>_<slug>_*` namespaces. Call sites type-assert, as for
// SnapshotCreator.
type FilteredDropper interface {
	DropMatchingFiltered(ctx context.Context, name string, keep func(string) bool) (int, error)
}

// A conn whose method drifted from the interface would fail the call
// site's type assertion silently and drop unfiltered.
var (
	_ FilteredDropper = esConn{}
	_ FilteredDropper = redisConn{}
)

func (c esConn) DropMatchingFiltered(ctx context.Context, n string, keep func(string) bool) (int, error) {
	dropped, err := c.d.DropMatchingFiltered(ctx, n, keep)
	return len(dropped), err
}

func (c redisConn) DropMatchingFiltered(ctx context.Context, n string, keep func(string) bool) (int, error) {
	return c.d.DropPrefixFiltered(ctx, n, keep)
}
