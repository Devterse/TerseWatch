package ai

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/Devterse/TerseWatch/internal/domain"
)

// evalExpected is testdata/eval/<scenario>/expected.yaml.
type evalExpected struct {
	RootCauseTarget string   `yaml:"root_cause_target"`
	CauseCategory   string   `yaml:"cause_category"`
	CauseKeywords   []string `yaml:"cause_keywords"` // any of these should appear in Analysis.Cause
	MustCite        []string `yaml:"must_cite"`
	// KeyFacts are substrings each listed evidence item must still contain
	// in the masked prompt actually sent to Claude (every must_cite ID needs
	// an entry): masking must not erase the facts the diagnosis rests on.
	KeyFacts           map[string][]string `yaml:"key_facts"`
	AllowedConfidence  []string            `yaml:"allowed_confidence"`
	ExpectInsufficient bool                `yaml:"expect_insufficient"`
}

type evalScenario struct {
	Name     string
	Context  domain.IncidentContext
	Expected evalExpected
}

const evalDir = "testdata/eval"

// loadEvalScenarios reads every scenario under testdata/eval. Shared by the
// default fixture test and the aieval harness.
func loadEvalScenarios(t *testing.T) []evalScenario {
	t.Helper()
	entries, err := os.ReadDir(evalDir)
	if err != nil {
		t.Fatalf("read %s: %v", evalDir, err)
	}
	var out []evalScenario
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(evalDir, e.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "evidence.json"))
		if err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		var sc evalScenario
		sc.Name = e.Name()
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&sc.Context); err != nil {
			t.Fatalf("%s/evidence.json: %v", e.Name(), err)
		}
		y, err := os.ReadFile(filepath.Join(dir, "expected.yaml"))
		if err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		yd := yaml.NewDecoder(bytes.NewReader(y))
		yd.KnownFields(true)
		if err := yd.Decode(&sc.Expected); err != nil {
			t.Fatalf("%s/expected.yaml: %v", e.Name(), err)
		}
		out = append(out, sc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func TestEvalFixturesValid(t *testing.T) {
	scs := loadEvalScenarios(t)
	want := []string{"bad_deploy_before_errors", "connection_pool_exhaustion", "db_lock_contention", "disk_full", "insufficient_evidence", "redis_maxmemory_eviction"}
	if len(scs) != len(want) {
		t.Fatalf("got %d scenarios, want %d", len(scs), len(want))
	}
	masker, _ := NewMasker(nil)
	for i, sc := range scs {
		t.Run(sc.Name, func(t *testing.T) {
			if sc.Name != want[i] {
				t.Fatalf("scenario %q, want %q", sc.Name, want[i])
			}
			ex := sc.Expected
			if ex.RootCauseTarget == "" || ex.CauseCategory == "" || len(ex.AllowedConfidence) == 0 || len(ex.CauseKeywords) == 0 {
				t.Fatalf("incomplete expected.yaml: %+v", ex)
			}
			for _, c := range ex.AllowedConfidence {
				switch domain.Confidence(c) {
				case domain.ConfidenceHigh, domain.ConfidenceMedium, domain.ConfidenceLow:
				default:
					t.Fatalf("bad confidence %q", c)
				}
			}
			if sc.Context.Incident.ID == 0 || len(sc.Context.Evidence) == 0 {
				t.Fatal("empty context")
			}
			ids := map[string]bool{}
			for _, it := range sc.Context.Evidence {
				if it.ID == "" || ids[it.ID] {
					t.Fatalf("missing/duplicate evidence id %q", it.ID)
				}
				ids[it.ID] = true
				// fixtures are stored masked: masking must be a no-op
				if m := masker.Mask(it.Summary); m != it.Summary {
					t.Errorf("%s not masked:\n%q\n%q", it.ID, it.Summary, m)
				}
			}
			for _, id := range ex.MustCite {
				if !ids[id] {
					t.Fatalf("must_cite %s not in evidence", id)
				}
			}
			// must_cite evidence survives the default token budget
			br := applyBudget(sc.Context, defaultInputBudget())
			kept := map[string]bool{}
			for _, it := range br.ctx.Evidence {
				kept[it.ID] = true
			}
			for _, id := range ex.MustCite {
				if !kept[id] {
					t.Fatalf("must_cite %s dropped by budget", id)
				}
			}
			// key facts survive budget + masking in the prompt actually sent
			for _, id := range ex.MustCite {
				if len(ex.KeyFacts[id]) == 0 {
					t.Fatalf("must_cite %s has no key_facts", id)
				}
			}
			sent := promptLines(masker.Mask(buildUserPrompt(br)))
			for id, facts := range ex.KeyFacts {
				line, ok := sent[id]
				if !ok {
					t.Fatalf("key_facts %s not in the sent prompt", id)
				}
				for _, f := range facts {
					if !strings.Contains(line, f) {
						t.Errorf("%s lost key fact %q after masking:\n%s", id, f, line)
					}
				}
			}
			targets := map[string]bool{sc.Context.Incident.RootCause: true}
			for _, im := range sc.Context.Incident.Impacted {
				targets[im] = true
			}
			if !targets[ex.RootCauseTarget] {
				t.Fatalf("root_cause_target %q not among incident targets", ex.RootCauseTarget)
			}
		})
	}
}

// promptLines maps evidence IDs to their rendered line in a prompt.
func promptLines(prompt string) map[string]string {
	out := map[string]string{}
	for _, ln := range strings.Split(prompt, "\n") {
		if strings.HasPrefix(ln, "[E") {
			if end := strings.IndexByte(ln, ']'); end > 0 {
				out[ln[1:end]] = ln
			}
		}
	}
	return out
}
