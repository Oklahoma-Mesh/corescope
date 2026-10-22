package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/meshcore-analyzer/dbconfig"
)

// #2058: the planner has no cardinality statistics because ANALYZE has never
// run, so it picks a plain index over the partial index built for the query.
// That upkeep is SQLite's: Postgres's autoanalyze keeps its statistics (D23),
// so on Postgres the refresh and the first-start build do nothing.

// Before the build learned about Postgres it looked for sqlite_stat1, found
// none, and warned on every start of an ANALYZE that the refresh then skipped:
// an operator saw a stall announced that never came.
func TestPlannerStatsUpkeepIsANoopOnPostgres(t *testing.T) {
	s := newTestStore(t)

	var buf bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(orig)

	if s.EnsurePlannerStats(10000) {
		t.Error("EnsurePlannerStats reported a build on Postgres")
	}
	if s.RefreshPlannerStats(10000) {
		t.Error("RefreshPlannerStats reported a refresh on Postgres")
	}
	if out := buf.String(); strings.Contains(out, "no planner statistics") {
		t.Errorf("warned about building statistics on Postgres: %s", out)
	}
	if !s.lastPlannerStatsRefresh().IsZero() {
		t.Error("a refresh that did not run recorded a time")
	}
}

func TestAnalysisLimitConfigDefault_Issue2058(t *testing.T) {
	cases := []struct {
		name string
		cfg  *Config
		want int
	}{
		// Zero means "no limit" to SQLite, so an unset config must not be
		// passed through as 0: that would turn a 2 second refresh into the
		// 242.9s unbounded ANALYZE measured on the staging database.
		{"no db section", &Config{}, 10000},
		{"db section, limit unset", &Config{DB: &dbconfig.DBConfig{}}, 10000},
		{"explicit limit", &Config{DB: &dbconfig.DBConfig{AnalysisLimit: 1000}}, 1000},
		{"disabled", &Config{DB: &dbconfig.DBConfig{AnalysisLimit: -1}}, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.AnalysisLimit(); got != tc.want {
				t.Errorf("AnalysisLimit() = %d, want %d", got, tc.want)
			}
		})
	}
}

// The default is not a free choice: 400 and 1000 were measured to leave the
// channel-query plan unchanged on the staging database, so a well-meant edit
// back to SQLite's documented 400 would quietly return this to a no-op.
func TestAnalysisLimitDefaultIsHighEnoughToMatter_Issue2058(t *testing.T) {
	const measuredIneffective = 1000
	if got := (&Config{}).AnalysisLimit(); got <= measuredIneffective {
		t.Errorf("default analysis_limit is %d; %d and below were measured to leave the plan unchanged on a 9.4 GB database",
			got, measuredIneffective)
	}
}

func TestAnalysisLimitSurvivesTheConfigFile_Issue2058(t *testing.T) {
	// The knob is only useful if it survives the config file. The field lives in
	// internal/dbconfig, so a wrong json tag there would leave the accessor
	// returning the default however the operator set it.
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"db":{"analysisLimit":123}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got := cfg.AnalysisLimit(); got != 123 {
		t.Errorf("analysisLimit did not survive the config file: got %d, want 123", got)
	}
}
