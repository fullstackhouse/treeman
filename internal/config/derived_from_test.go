package config

import (
	"strings"
	"testing"
)

// TestValidateDerivedFrom covers each rule `databases[].derived_from`
// (FSH P5) is held to at config load.
func TestValidateDerivedFrom(t *testing.T) {
	pg := DatabaseConfig{Engine: "postgres", NameTemplate: "app_{slug}"}
	es := func(mod func(*DatabaseConfig)) DatabaseConfig {
		d := DatabaseConfig{Engine: "opensearch", KeyPrefix: "app_{slug}-", DerivedFrom: "postgres"}
		if mod != nil {
			mod(&d)
		}
		return d
	}
	cases := []struct {
		name string
		dbs  []DatabaseConfig
		main []DatabaseOverlay // main_worktree.databases
		want string            // substring of the error; empty = valid
	}{
		{
			name: "an index derived from the earlier postgres entry is valid",
			dbs:  []DatabaseConfig{pg, es(nil)},
		},
		{
			name: "aliases resolve to their family on both sides",
			dbs: []DatabaseConfig{
				{Engine: "postgresql", NameTemplate: "app_{slug}"},
				{Engine: "elasticsearch", KeyPrefix: "app_{slug}-", DerivedFrom: "postgres"},
				{Engine: "opensearch", KeyPrefix: "other_{slug}-", DerivedFrom: "postgresql"},
			},
		},
		{
			name: "a later entry of the same family does not make the source ambiguous",
			dbs:  []DatabaseConfig{pg, es(nil), {Engine: "postgres", NameTemplate: "reporting_{slug}"}},
		},
		{
			name: "only elasticsearch / opensearch entries may derive",
			dbs:  []DatabaseConfig{pg, {Engine: "redis", KeyPrefix: "app_{slug}:", DerivedFrom: "postgres"}},
			want: "databases[1]: derived_from is supported on elasticsearch / opensearch entries only",
		},
		{
			name: "an unknown engine family is rejected",
			dbs:  []DatabaseConfig{pg, es(func(d *DatabaseConfig) { d.DerivedFrom = "postgress" })},
			want: `databases[1].derived_from: unknown engine "postgress"`,
		},
		{
			name: "an s3 entry cannot be a source",
			dbs: []DatabaseConfig{
				{Engine: "s3", KeyPrefix: "myapp-{slug_dash}"},
				es(func(d *DatabaseConfig) { d.DerivedFrom = "s3" }),
			},
			want: "an s3 entry cannot be a source",
		},
		{
			name: "the source must be declared earlier",
			dbs:  []DatabaseConfig{es(nil), pg},
			want: `databases[0].derived_from: no entry before databases[0] has engine family "postgres"`,
		},
		{
			name: "an entry cannot derive from itself",
			dbs:  []DatabaseConfig{pg, es(func(d *DatabaseConfig) { d.DerivedFrom = "opensearch" })},
			want: "an entry cannot derive from itself",
		},
		{
			name: "exactly one earlier entry may carry the family",
			dbs:  []DatabaseConfig{pg, {Engine: "postgres", NameTemplate: "reporting_{slug}"}, es(nil)},
			want: `"postgres" is ambiguous — databases[0], databases[1] all have engine family "postgres"`,
		},
		{
			name: "the source cannot be derived itself",
			dbs: []DatabaseConfig{
				pg,
				es(nil),
				{Engine: "elasticsearch", KeyPrefix: "copy_{slug}-", DerivedFrom: "opensearch"},
			},
			want: `databases[2].derived_from: databases[1] is itself derived`,
		},
		{
			name: "the source cannot be branch_scoped",
			dbs: []DatabaseConfig{
				{Engine: "postgres", NameTemplate: "app_{slug}", BranchScoped: true},
				es(nil),
			},
			want: "databases[1].derived_from: databases[0] is branch_scoped",
		},
		{
			name: "the derived entry cannot be branch_scoped",
			dbs:  []DatabaseConfig{pg, es(func(d *DatabaseConfig) { d.BranchScoped = true })},
			want: "databases[1]: derived_from and branch_scoped are mutually exclusive",
		},
		{
			name: "the derived entry takes no dump",
			dbs:  []DatabaseConfig{pg, es(func(d *DatabaseConfig) { d.Dump = DumpList{{Path: "seed.ndjson"}} })},
			want: "databases[1]: a derived entry takes no `dump:`",
		},
		{
			name: "the derived entry takes no test_clones",
			dbs: []DatabaseConfig{pg, es(func(d *DatabaseConfig) {
				d.TestClones = &TestClonesSpec{NameTemplate: "app_{slug}_test_{n}-"}
			})},
			want: "databases[1]: a derived entry takes no `test_clones:`",
		},
		{
			name: "nor from its main_worktree overlay",
			dbs:  []DatabaseConfig{pg, es(nil)},
			main: []DatabaseOverlay{{}, {TestClones: &TestClonesSpec{NameTemplate: "app_main_test_{n}-"}}},
			want: "main_worktree.databases[1]: databases[1] is derived and takes no `test_clones:`",
		},
		{
			name: "the source's main_worktree overlay may add test_clones",
			dbs:  []DatabaseConfig{pg, es(nil)},
			main: []DatabaseOverlay{{TestClones: &TestClonesSpec{NameTemplate: "app_main_test_{n}"}}},
		},
		{
			name: "the derived entry takes no prewarm",
			dbs:  []DatabaseConfig{pg, es(func(d *DatabaseConfig) { d.Prewarm = 2 })},
			want: "databases[1]: a derived entry takes no `prewarm:`",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Databases: tc.dbs, MainWorktree: MainWorktreeConfig{Databases: tc.main}}
			err := cfg.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("want valid, got: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("want an error containing %q, got none", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error containing %q, got: %v", tc.want, err)
			}
		})
	}
}

// TestDerivedFromIndex: derived_from resolves to the single earlier entry
// of the named family, and to -1 whenever it names none.
func TestDerivedFromIndex(t *testing.T) {
	cfg := Config{Databases: []DatabaseConfig{
		{Engine: "mysql", NameTemplate: "app_{slug}"},
		{Engine: "postgresql", NameTemplate: "app_{slug}"},
		{Engine: "opensearch", KeyPrefix: "a_{slug}-", DerivedFrom: "postgres"},
		{Engine: "opensearch", KeyPrefix: "b_{slug}-"},
		{Engine: "opensearch", KeyPrefix: "c_{slug}-", DerivedFrom: "mongodb"},
		{Engine: "postgres", NameTemplate: "reporting_{slug}"},
		{Engine: "opensearch", KeyPrefix: "d_{slug}-", DerivedFrom: "postgres"},
		{Engine: "opensearch", KeyPrefix: "e_{slug}-", DerivedFrom: "nope"},
	}}
	for i, want := range []int{-1, -1, 1, -1, -1, -1, -1, -1} {
		if got := cfg.DerivedFromIndex(i); got != want {
			t.Errorf("DerivedFromIndex(%d) = %d, want %d", i, got, want)
		}
	}
	for _, i := range []int{-1, len(cfg.Databases)} {
		if got := cfg.DerivedFromIndex(i); got != -1 {
			t.Errorf("DerivedFromIndex(%d) out of range = %d, want -1", i, got)
		}
	}
}
