package config

// FSH patch P5 (FORK.md): `databases[].derived_from` — an entry built
// from another entry's database, prepared after it and keyed on it.

import (
	"fmt"
	"strings"

	"github.com/stubbedev/treeman/internal/engine"
)

// DerivedFromIndex returns the index of the entry databases[i] derives
// from: the one entry before it whose engine family its derived_from
// names. -1 when databases[i] declares no derived_from, or the name does
// not resolve to exactly one earlier entry (Validate says why).
func (c *Config) DerivedFromIndex(i int) int {
	if i < 0 || i >= len(c.Databases) {
		return -1
	}
	if m := c.derivedCandidates(i); len(m) == 1 {
		return m[0]
	}
	return -1
}

// derivedCandidates lists the entries before databases[i] whose engine
// family is the one its derived_from names.
func (c *Config) derivedCandidates(i int) []int {
	fam, ok := engine.Canonical(c.Databases[i].DerivedFrom)
	if !ok {
		return nil
	}
	var out []int
	for j := range c.Databases[:i] {
		if f, ok := engine.Canonical(c.Databases[j].Engine); ok && f == fam {
			out = append(out, j)
		}
	}
	return out
}

// validateDerivedFrom checks every entry that declares derived_from.
// Only prepareES implements the derived rebuild decision, so only
// elasticsearch / opensearch entries may declare one. The source must be
// a single EARLIER entry — which also rules out cycles and self-reference
// — built through the template cache (not s3, not branch_scoped) and not
// derived itself, since only a template-built source says whether its
// database was just reset to template state. The derived entry is never
// a fan-out source: no dump, test_clones (its main_worktree overlay's
// included) or prewarm, and no branch_scoped.
func (c *Config) validateDerivedFrom() []error {
	var errs []error
	for i, d := range c.Databases {
		if d.DerivedFrom == "" {
			continue
		}
		path := fmt.Sprintf("databases[%d]", i)
		if fam, ok := engine.Canonical(d.Engine); ok && fam != engine.FamilyES {
			errs = append(errs, fmt.Errorf(
				"%s: derived_from is supported on elasticsearch / opensearch entries only (engine %q)", path, d.Engine))
		}
		errs = append(errs, c.validateDerivedSource(i, path)...)
		if d.BranchScoped {
			errs = append(errs, fmt.Errorf(
				"%s: derived_from and branch_scoped are mutually exclusive — a branch_scoped namespace bypasses the template cache a derived entry is keyed in", path))
		}
		if len(d.Dump) > 0 {
			errs = append(errs, fmt.Errorf(
				"%s: a derived entry takes no `dump:` — its content comes from its source through `seed:`", path))
		}
		if d.TestClones != nil {
			errs = append(errs, fmt.Errorf(
				"%s: a derived entry takes no `test_clones:` — its in-place rebuild (source left as it was) has no template to fan clones out from", path))
		}
		if i < len(c.MainWorktree.Databases) && c.MainWorktree.Databases[i].TestClones != nil {
			errs = append(errs, fmt.Errorf(
				"main_worktree.databases[%d]: %s is derived and takes no `test_clones:` — its in-place rebuild (source left as it was) has no template to fan clones out from", i, path))
		}
		if d.Prewarm > 0 {
			errs = append(errs, fmt.Errorf(
				"%s: a derived entry takes no `prewarm:` — its in-place rebuild (source left as it was) has no template to claim a spare of", path))
		}
	}
	return errs
}

// validateDerivedSource checks what databases[i].derived_from resolves to.
func (c *Config) validateDerivedSource(i int, path string) []error {
	d := c.Databases[i]
	fam, ok := engine.Canonical(d.DerivedFrom)
	if !ok {
		return []error{fmt.Errorf("%s.derived_from: unknown engine %q (allowed: %s)", path, d.DerivedFrom, engine.KnownList())}
	}
	if fam == engine.FamilyS3 {
		return []error{fmt.Errorf(
			"%s.derived_from: an s3 entry cannot be a source — a bucket is not built from a template, so it has no fingerprint to derive from", path)}
	}
	m := c.derivedCandidates(i)
	if len(m) == 0 {
		return []error{fmt.Errorf(
			"%s.derived_from: no entry before databases[%d] has engine family %q — declare the source first (an entry cannot derive from itself)",
			path, i, fam)}
	}
	if len(m) > 1 {
		names := make([]string, len(m))
		for k, j := range m {
			names[k] = fmt.Sprintf("databases[%d]", j)
		}
		return []error{fmt.Errorf(
			"%s.derived_from: %q is ambiguous — %s all have engine family %q, and the source must be the only one before it",
			path, d.DerivedFrom, strings.Join(names, ", "), fam)}
	}
	src := c.Databases[m[0]]
	var errs []error
	if src.DerivedFrom != "" {
		errs = append(errs, fmt.Errorf(
			"%s.derived_from: databases[%d] is itself derived (derived_from %q) — derive from a template-built entry instead",
			path, m[0], src.DerivedFrom))
	}
	if src.BranchScoped {
		errs = append(errs, fmt.Errorf(
			"%s.derived_from: databases[%d] is branch_scoped — its namespace bypasses the template cache, so it has no fingerprint to derive from",
			path, m[0]))
	}
	return errs
}
