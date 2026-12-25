package main

// RED tests for `meta content put | detect | status` and the content block of `meta report`
// (contract: SPEC-content.md, "meta content — store user-facing content and detect whether each line is
// backed by findings"). They drive the CLI only, through the same in-process harness as the rest of the
// package (meta / must / errKind in helpers_test.go), so they compile before the command exists.
//
// Conventions pinned here where the SPEC leaves a detail open, taken from the kernel as it stands
// (main.go output contract, internal/kerr, help.txt "Exit codes", and how claim add / gates / report behave):
//
//   - Exit 0 = success, result JSON on stdout. Exit 1 = a verdict (invalid object, failing check), the full
//     JSON report on stdout. Exit 2 = could not run: stdout empty, {"error":{"kind","message"}} on stderr.
//     kerr.ExitVerdict (1) is the code `gate G2` / `gate G6` use for a failing verdict, so it is the code
//     `content detect` returns when an item is unsupported or contested, and the code `content status`
//     returns for stale / never_detected.
//   - `content put` with an items file that breaks a ContentSet rule behaves like `claim add` with a bad
//     claim: exit 1, {"valid":false,"errors":[{instance_location,keyword_location,message}]} on stdout
//     (schema.Error shape, as `meta validate` prints), and the failed attempt is logged (ok=false).
//     Each rule is pinned by the instance_location of its error (the JSON pointer of the offending item
//     or field), which is what makes the error "specific".
//   - A bad --name slug is a usage error (exit 2, kind "usage"): it is a flag value, not file content.
//   - `content detect` without findings.jsonl: exit 2, kind "precondition" (the kernel's kind for "an
//     earlier step has not run", e.g. graph build without claims), and the message names `findings verify`.
//   - A rule id that is not a finding: exit 2, kind "rules_unknown_finding" (the SPEC's code), stderr
//     lists every unknown id.
//   - An invalid regex in rules or framing: exit 2, kind "usage" (the kernel's kind for malformed input
//     the caller must fix), stderr names the finding id (rules) and the pattern.
//   - Ledger: every command logs itself under its command name ("content put", "content detect"; cf.
//     "findings verify", "gate G2"). The SPEC's "event kind content_detect" is pinned as data.kind on the
//     "content detect" event (the way `ledger append` carries data.kind), and that event's data carries
//     the summary (counts, content_sha256).
//   - finding_ids and independent_publishers are JSON arrays, never null (the kernel initialises empty
//     slices, e.g. ValidateResult.Errors), sorted.
//   - how_checked.json "content" is sorted by name (D-050: output is deterministic and sorted).
//   - Items without an id get c-%04d of their 1-based position in the array (not of a separate counter).
//   - status hashes the rules copy stored in the run (<run>/content/<slug>/rules.json): that copy is what
//     the SPEC says is kept so status can be answered from the run alone.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

const contentFixtures = "testdata/content"

func contentFile(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join(contentFixtures, name))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
	return p
}

func sha256hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func readBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// contentRun builds the synthetic e2e run for real (run init, cover, one D2 token per agent/region, claim
// add for each fixture claim, claims merge, findings verify) and returns the run dir and the finding ids by
// label: located_in (verified, a+b), has_part_delta (single_source), beta_gamma (single_source),
// headcount_12000 (verified, in a disagreement), headcount_15000 (single_source, in a disagreement).
func contentRun(t *testing.T) (string, map[string]string) {
	t.Helper()
	dir := newRun(t, "deep", true)
	tokens := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(string(readFixture(t, "claims.jsonl"))), "\n") {
		var in struct {
			Agent  string          `json:"agent"`
			Region string          `json:"region"`
			Claim  json.RawMessage `json:"claim"`
		}
		if err := json.Unmarshal([]byte(l), &in); err != nil {
			t.Fatal(err)
		}
		k := in.Agent + "/" + in.Region
		if tokens[k] == "" {
			tokens[k] = token(t, dir, "D2", in.Region, in.Agent)
		}
		must(t, string(in.Claim), "claim add", dir, "--token", tokens[k])
	}
	must(t, "", "claims merge", dir)
	must(t, "", "findings verify", dir)
	ids := map[string]string{}
	for _, f := range readJSONL(t, filepath.Join(dir, "findings.jsonl")) {
		k := f["key"].(map[string]any)
		label := k["subject"].(string) + "|" + k["relation"].(string) + "|" + k["object"].(string)
		if v, ok := f["value"]; ok {
			label += "=" + strconv.FormatFloat(v.(float64), 'f', -1, 64)
		}
		switch label {
		case "org alpha|located_in|city one":
			ids["located_in"] = f["id"].(string)
		case "org alpha|has_part|unit delta":
			ids["has_part_delta"] = f["id"].(string)
		case "org beta|has_part|unit gamma":
			ids["beta_gamma"] = f["id"].(string)
		case "org alpha|headcount|org alpha=12000":
			ids["headcount_12000"] = f["id"].(string)
		case "org alpha|headcount|org alpha=15000":
			ids["headcount_15000"] = f["id"].(string)
		}
	}
	if len(ids) != 5 {
		t.Fatalf("fixture findings changed: %v", ids)
	}
	return dir, ids
}

// rulesFile writes a rules template with {{label}} replaced by finding ids, outside the run.
func rulesFile(t *testing.T, tmpl string, ids map[string]string) string {
	t.Helper()
	s := string(readBytes(t, contentFile(t, tmpl)))
	for k, v := range ids {
		s = strings.ReplaceAll(s, "{{"+k+"}}", v)
	}
	if strings.Contains(s, "{{") {
		t.Fatalf("unfilled placeholder in %s: %s", tmpl, s)
	}
	p := filepath.Join(t.TempDir(), "rules.json")
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func ledgerEvents(t *testing.T, dir string) []map[string]any {
	t.Helper()
	out := must(t, "", "ledger show", dir).stdout // exit 0 = the hash chain verifies
	var evs []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		var ev map[string]any
		if err := json.Unmarshal([]byte(l), &ev); err != nil {
			t.Fatalf("ledger line %q: %v", l, err)
		}
		evs = append(evs, ev)
	}
	return evs
}

func eventsFor(evs []map[string]any, command string) []map[string]any {
	var out []map[string]any
	for _, ev := range evs {
		if ev["command"] == command {
			out = append(out, ev)
		}
	}
	return out
}

func contentDir(dir, slug string) string { return filepath.Join(dir, "content", slug) }

type detection struct {
	ID                    string   `json:"id"`
	Section               *string  `json:"section"`
	TStart                *float64 `json:"t_start"`
	TEnd                  *float64 `json:"t_end"`
	Text                  string   `json:"text"`
	Verdict               string   `json:"verdict"`
	FindingIDs            []string `json:"finding_ids"`
	IndependentPublishers []string `json:"independent_publishers"`
}

func readDetections(t *testing.T, path string) []detection {
	t.Helper()
	var out []detection
	for i, m := range readJSONL(t, path) {
		for _, f := range []string{"finding_ids", "independent_publishers"} {
			if _, ok := m[f].([]any); !ok {
				t.Fatalf("detections line %d: %s must be a JSON array (never null or absent): %v", i+1, f, m)
			}
		}
		b, _ := json.Marshal(m)
		var d detection
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func countsOf(t *testing.T, v any) map[string]int {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("counts is not an object: %v", v)
	}
	out := map[string]int{}
	for k, n := range m {
		if f := n.(float64); f != 0 {
			out[k] = int(f)
		}
	}
	return out
}

func sortedIDs(ids ...string) []string {
	out := append([]string{}, ids...)
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------------------------------------------
// put

func TestContentPutStoresBytesAndMeta(t *testing.T) {
	dir, _ := contentRun(t)
	in := contentFile(t, "items.json")
	raw := readBytes(t, in)
	out := must(t, "", "content put", dir, "--name", "film-script", "--file", in).json(t)
	if out["name"] != "film-script" || out["items"] != float64(12) || out["content_sha256"] != sha256hex(raw) {
		t.Fatalf("put stdout %v", out)
	}
	if p, _ := out["path"].(string); !strings.HasSuffix(filepath.ToSlash(p), "content/film-script/content.json") {
		t.Fatalf("put path %v", out["path"])
	}
	// The input bytes are stored unchanged (not re-marshalled, not normalised).
	if got := readBytes(t, filepath.Join(contentDir(dir, "film-script"), "content.json")); !bytes.Equal(got, raw) {
		t.Fatalf("content.json is not a byte copy of the input:\n%s", got)
	}
	var meta map[string]any
	readJSON(t, filepath.Join(contentDir(dir, "film-script"), "meta.json"), &meta)
	if meta["name"] != "film-script" || meta["items"] != float64(12) || meta["content_sha256"] != sha256hex(raw) {
		t.Fatalf("meta.json %v", meta)
	}
	if _, err := time.Parse(time.RFC3339Nano, meta["put_at"].(string)); err != nil {
		t.Fatalf("meta.json put_at %v: %v", meta["put_at"], err)
	}
	puts := eventsFor(ledgerEvents(t, dir), "content put")
	if len(puts) != 1 || puts[0]["ok"] != true {
		t.Fatalf("content put ledger events %v", puts)
	}
	must(t, "", "validate", filepath.Join(dir, "ledger.jsonl"))
}

func TestContentPutSlugRule(t *testing.T) {
	dir, _ := contentRun(t)
	in := contentFile(t, "items-clean.json")
	// ^[a-z0-9][a-z0-9-]{0,63}$ : 1..64 chars, lower-case alnum or '-', not starting with '-'.
	for _, ok := range []string{"a", "9", "film-script-v2", "a" + strings.Repeat("-", 63)} {
		must(t, "", "content put", dir, "--name", ok, "--file", in)
	}
	for _, bad := range []string{"", "Film", "film_script", "-lead", "film script", "a/b", "..", "a" + strings.Repeat("b", 64)} {
		if k := meta(t, "", "content put", dir, "--name", bad, "--file", in).errKind(t); k != "usage" {
			t.Errorf("slug %q: kind %q, want usage", bad, k)
		}
		if bad != "" && bad != ".." {
			if _, err := os.Stat(contentDir(dir, bad)); err == nil {
				t.Errorf("slug %q was stored", bad)
			}
		}
	}
}

func TestContentPutUsageAndIO(t *testing.T) {
	dir, _ := contentRun(t)
	in := contentFile(t, "items-clean.json")
	if k := meta(t, "", "content put", dir, "--name", "x").errKind(t); k != "usage" { // no --file
		t.Errorf("missing --file: %q", k)
	}
	if k := meta(t, "", "content put", dir, "--file", in).errKind(t); k != "usage" { // no --name
		t.Errorf("missing --name: %q", k)
	}
	if k := meta(t, "", "content put", "--name", "x", "--file", in).errKind(t); k != "usage" { // no run dir
		t.Errorf("missing run dir: %q", k)
	}
	if k := meta(t, "", "content put", dir, "--name", "x", "--file", filepath.Join(t.TempDir(), "nope.json")).errKind(t); k != "io" {
		t.Errorf("missing file: %q", k)
	}
	if k := meta(t, "", "content put", filepath.Join(dir, "nope"), "--name", "x", "--file", in).errKind(t); k != "not_a_run" {
		t.Errorf("not a run: %q", k)
	}
}

// Each ContentSet rule rejects with its own error, located at the offending item or field; nothing is
// stored and the failed attempt is in the ledger.
func TestContentPutValidationRules(t *testing.T) {
	cases := []struct {
		file string
		loc  string // instance_location of the error that names the broken rule ("" = any location)
		why  string
	}{
		{"bad/empty.json", "", "at least 1 item"},
		{"bad/not-array.json", "", "the file is a JSON array of items"},
		{"bad/missing-text.json", "/0", "text is required"},
		{"bad/empty-text.json", "/0/text", "text non-empty"},
		{"bad/blank-text.json", "/1/text", "text non-empty after trim"},
		{"bad/dup-id.json", "/2/id", "id unique when present (the later duplicate is named)"},
		{"bad/t-order.json", "/0/t_end", "t_end >= t_start"},
		{"bad/t-type.json", "/0/t_start", "t_start is a number"},
	}
	dir, _ := contentRun(t)
	for i, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			slug := "bad-" + strconv.Itoa(i)
			r := meta(t, "", "content put", dir, "--name", slug, "--file", contentFile(t, c.file))
			if r.code != 1 {
				t.Fatalf("%s (%s): want exit 1 (invalid), got %d\nstdout %s\nstderr %s", c.file, c.why, r.code, r.stdout, r.stderr)
			}
			var out struct {
				Valid  *bool `json:"valid"`
				Errors []struct {
					InstanceLocation string `json:"instance_location"`
					KeywordLocation  string `json:"keyword_location"`
					Message          string `json:"message"`
				} `json:"errors"`
			}
			if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || out.Valid == nil || *out.Valid {
				t.Fatalf("%s: want {valid:false, errors[]}, got %s", c.file, r.stdout)
			}
			if len(out.Errors) == 0 {
				t.Fatalf("%s: no errors listed", c.file)
			}
			found := c.loc == ""
			for _, e := range out.Errors {
				if e.Message == "" {
					t.Errorf("%s: error without a message %+v", c.file, e)
				}
				if c.loc != "" && (e.InstanceLocation == c.loc || strings.HasPrefix(e.InstanceLocation, c.loc+"/")) {
					found = true
				}
			}
			if !found {
				t.Fatalf("%s (%s): no error at %s: %+v", c.file, c.why, c.loc, out.Errors)
			}
			if _, err := os.Stat(contentDir(dir, slug)); err == nil {
				t.Fatalf("%s: rejected set was stored", c.file)
			}
		})
	}
	var failed int
	for _, ev := range eventsFor(ledgerEvents(t, dir), "content put") {
		if ev["ok"] == false {
			failed++
		}
	}
	if failed != len(cases) {
		t.Fatalf("want %d failed content put events, got %d", len(cases), failed)
	}
}

// Re-putting a slug replaces the files; history is in the ledger (two events, each with its hash).
func TestContentPutReplaceIsLoggedTwice(t *testing.T) {
	dir, _ := contentRun(t)
	v1, v2 := contentFile(t, "items.json"), contentFile(t, "items-v2.json")
	must(t, "", "content put", dir, "--name", "script", "--file", v1)
	out := must(t, "", "content put", dir, "--name", "script", "--file", v2).json(t)
	raw2 := readBytes(t, v2)
	if out["items"] != float64(2) || out["content_sha256"] != sha256hex(raw2) {
		t.Fatalf("re-put stdout %v", out)
	}
	if got := readBytes(t, filepath.Join(contentDir(dir, "script"), "content.json")); !bytes.Equal(got, raw2) {
		t.Fatal("re-put did not replace content.json")
	}
	var meta map[string]any
	readJSON(t, filepath.Join(contentDir(dir, "script"), "meta.json"), &meta)
	if meta["items"] != float64(2) || meta["content_sha256"] != sha256hex(raw2) {
		t.Fatalf("re-put meta.json %v", meta)
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "content"))
	if len(entries) != 1 {
		t.Fatalf("re-put must replace, not add a set: %v", entries)
	}
	puts := eventsFor(ledgerEvents(t, dir), "content put")
	if len(puts) != 2 || puts[0]["ok"] != true || puts[1]["ok"] != true {
		t.Fatalf("want two ok content put events, got %v", puts)
	}
	h1, _ := puts[0]["data"].(map[string]any)["content_sha256"].(string)
	h2, _ := puts[1]["data"].(map[string]any)["content_sha256"].(string)
	if h1 != sha256hex(readBytes(t, v1)) || h2 != sha256hex(raw2) {
		t.Fatalf("ledger history must carry each version's content_sha256: %q %q", h1, h2)
	}
	must(t, "", "validate", filepath.Join(dir, "ledger.jsonl"))
}

// ---------------------------------------------------------------------------------------------------
// detect

// detectFixture: the main items set, put and detected with the rules and framing fixtures.
func detectFixture(t *testing.T) (dir string, ids map[string]string, rules string, r res) {
	t.Helper()
	dir, ids = contentRun(t)
	must(t, "", "content put", dir, "--name", "film", "--file", contentFile(t, "items.json"))
	rules = rulesFile(t, "rules.tmpl.json", ids)
	r = meta(t, "", "content detect", dir, "--name", "film", "--rules", rules, "--framing", contentFile(t, "framing.json"))
	return
}

// Every verdict is reachable and the precedence order holds; one assertion per item says which rule it pins.
func TestContentDetectVerdictsAndPrecedence(t *testing.T) {
	dir, ids, _, r := detectFixture(t)
	if r.code != 1 {
		t.Fatalf("detect with unsupported and contested items: want exit 1, got %d\nstdout %s\nstderr %s", r.code, r.stdout, r.stderr)
	}
	det := readDetections(t, filepath.Join(contentDir(dir, "film"), "detections.jsonl"))
	type want struct {
		id, verdict string
		findings    []string
		publishers  []string
		why         string
	}
	loc, delta, gamma, h12, h15 := ids["located_in"], ids["has_part_delta"], ids["beta_gamma"], ids["headcount_12000"], ids["headcount_15000"]
	ab, abc := []string{"a.example", "b.example"}, []string{"a.example", "b.example", "c.example"}
	wants := []want{
		{"open", "framing", nil, nil, "2: framing pattern beats a fact marker (the year 2026)"},
		{"c-0002", "verified", []string{loc}, ab, "1: verified finding; id by position"},
		{"parts", "verified", sortedIDs(loc, delta), ab, "1: verified beats single_source"},
		{"c-0004", "single_source", []string{gamma}, []string{"c.example"}, "1: only single_source findings; id by position"},
		{"size", "contested", []string{h12}, []string{"a.example", "c.example"}, "1: a verified finding in a conflict is contested"},
		{"size-and-place", "contested", sortedIDs(loc, h12), abc, "1: contested beats verified"},
		{"other-size", "contested", []string{h15}, []string{"b.example"}, "1: a single_source finding in a conflict is contested"},
		{"founded", "unsupported", nil, nil, "3: digits are a fact marker"},
		{"launch", "unsupported", nil, nil, "3: an ISO-like date is a fact marker"},
		{"target", "unsupported", nil, nil, "3: a brief target (case-insensitive literal) is a fact marker"},
		{"mood", "framing", nil, nil, "4: nothing matched"},
		{"imagine-fact", "verified", []string{loc}, ab, "1 beats 2: a matched finding beats a framing pattern"},
	}
	if len(det) != len(wants) {
		t.Fatalf("detections: %d lines, want %d (one per item, item order)", len(det), len(wants))
	}
	for i, w := range wants {
		d := det[i]
		if d.ID != w.id || d.Verdict != w.verdict {
			t.Errorf("item %d (%s): got id %q verdict %q, want %q %q", i, w.why, d.ID, d.Verdict, w.id, w.verdict)
			continue
		}
		if w.findings == nil {
			w.findings = []string{}
		}
		if w.publishers == nil {
			w.publishers = []string{}
		}
		if !reflect.DeepEqual(d.FindingIDs, w.findings) {
			t.Errorf("item %s: finding_ids %v, want %v", w.id, d.FindingIDs, w.findings)
		}
		if !reflect.DeepEqual(d.IndependentPublishers, w.publishers) {
			t.Errorf("item %s: independent_publishers %v, want %v", w.id, d.IndependentPublishers, w.publishers)
		}
	}
	// Item fields are carried through.
	if d := det[0]; d.Section == nil || *d.Section != "intro" || d.TStart == nil || *d.TStart != 0 || d.TEnd == nil || *d.TEnd != 4.5 ||
		d.Text != "Imagine a company in 2026." {
		t.Errorf("item 0 fields not carried: %+v", d)
	}
	if d := det[1]; d.Section == nil || *d.Section != "place" || d.TStart == nil || *d.TStart != 4.5 || d.TEnd == nil || *d.TEnd != 9 {
		t.Errorf("item 1 fields not carried: %+v", d)
	}
}

func TestContentDetectSummaryAndBlocking(t *testing.T) {
	dir, _, rules, r := detectFixture(t)
	if r.code != 1 {
		t.Fatalf("exit %d, want 1\nstderr %s", r.code, r.stderr)
	}
	out := r.json(t)
	wantCounts := map[string]int{"framing": 2, "verified": 3, "single_source": 1, "contested": 3, "unsupported": 3}
	if got := countsOf(t, out["counts"]); !reflect.DeepEqual(got, wantCounts) {
		t.Fatalf("stdout counts %v, want %v", got, wantCounts)
	}
	content := readBytes(t, filepath.Join(contentDir(dir, "film"), "content.json"))
	findings := readBytes(t, filepath.Join(dir, "findings.jsonl"))
	if out["name"] != "film" || out["content_sha256"] != sha256hex(content) || out["findings_sha256"] != sha256hex(findings) ||
		out["rules_sha256"] != sha256hex(readBytes(t, rules)) {
		t.Fatalf("summary hashes %v", out)
	}
	var blocking []struct{ ID, Verdict, Text string }
	b, _ := json.Marshal(out["blocking"])
	json.Unmarshal(b, &blocking)
	var got []string
	for _, x := range blocking {
		got = append(got, x.ID+"="+x.Verdict)
		if x.Text == "" {
			t.Errorf("blocking entry without text: %+v", x)
		}
	}
	want := []string{"size=contested", "size-and-place=contested", "other-size=contested", "founded=unsupported", "launch=unsupported", "target=unsupported"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("blocking (item order) %v, want %v", got, want)
	}

	// The summary file: the same summary fields, with a timestamp.
	var sum map[string]any
	readJSON(t, filepath.Join(contentDir(dir, "film"), "detections.summary.json"), &sum)
	for _, k := range []string{"name", "content_sha256", "findings_sha256", "rules_sha256"} {
		if sum[k] != out[k] {
			t.Errorf("detections.summary.json %s = %v, stdout %v", k, sum[k], out[k])
		}
	}
	if got := countsOf(t, sum["counts"]); !reflect.DeepEqual(got, wantCounts) {
		t.Errorf("summary counts %v", got)
	}
	if _, err := time.Parse(time.RFC3339Nano, sum["detected_at"].(string)); err != nil {
		t.Errorf("detected_at %v: %v", sum["detected_at"], err)
	}
	// The rules used are kept in the run, byte for byte.
	if !bytes.Equal(readBytes(t, filepath.Join(contentDir(dir, "film"), "rules.json")), readBytes(t, rules)) {
		t.Error("content/film/rules.json is not a copy of --rules")
	}
}

func TestContentDetectCleanExitsZero(t *testing.T) {
	dir, ids := contentRun(t)
	must(t, "", "content put", dir, "--name", "clean", "--file", contentFile(t, "items-clean.json"))
	out := must(t, "", "content detect", dir, "--name", "clean", "--rules", rulesFile(t, "rules.tmpl.json", ids)).json(t)
	if got := countsOf(t, out["counts"]); !reflect.DeepEqual(got, map[string]int{"verified": 1, "single_source": 1, "framing": 1}) {
		t.Fatalf("counts %v", got)
	}
	if bl, ok := out["blocking"].([]any); !ok || len(bl) != 0 {
		t.Fatalf("blocking must be an empty array, got %v", out["blocking"])
	}
}

// --framing is optional: without it, a framing sentence that carries a fact marker is unsupported.
func TestContentDetectWithoutFraming(t *testing.T) {
	dir, ids := contentRun(t)
	must(t, "", "content put", dir, "--name", "film", "--file", contentFile(t, "items.json"))
	r := meta(t, "", "content detect", dir, "--name", "film", "--rules", rulesFile(t, "rules.tmpl.json", ids))
	if r.code != 1 {
		t.Fatalf("exit %d\nstderr %s", r.code, r.stderr)
	}
	det := readDetections(t, filepath.Join(contentDir(dir, "film"), "detections.jsonl"))
	if det[0].ID != "open" || det[0].Verdict != "unsupported" {
		t.Fatalf("without framing, %q must be unsupported: %+v", det[0].Text, det[0])
	}
	if det[11].Verdict != "verified" || det[10].Verdict != "framing" {
		t.Fatalf("other verdicts changed without framing: %+v %+v", det[10], det[11])
	}
	if got := countsOf(t, r.json(t)["counts"]); got["unsupported"] != 4 || got["framing"] != 1 {
		t.Fatalf("counts %v", got)
	}
}

// Same inputs give byte-identical detections.jsonl: twice in one run, and in a second run built the same way.
func TestContentDetectDeterministic(t *testing.T) {
	dir, ids, rules, _ := detectFixture(t)
	p := filepath.Join(contentDir(dir, "film"), "detections.jsonl")
	first := readBytes(t, p)
	time.Sleep(1100 * time.Millisecond) // a timestamp leaking into detections.jsonl would now differ
	meta(t, "", "content detect", dir, "--name", "film", "--rules", rules, "--framing", contentFile(t, "framing.json"))
	if second := readBytes(t, p); !bytes.Equal(first, second) {
		t.Fatalf("detections.jsonl differs between two runs:\n%s\n---\n%s", first, second)
	}
	dir2, ids2, _, _ := detectFixture(t)
	if !reflect.DeepEqual(ids, ids2) {
		t.Fatalf("fixture finding ids are not stable: %v %v", ids, ids2)
	}
	if third := readBytes(t, filepath.Join(contentDir(dir2, "film"), "detections.jsonl")); !bytes.Equal(first, third) {
		t.Fatalf("detections.jsonl differs across two runs of the same fixture:\n%s\n---\n%s", first, third)
	}
}

func TestContentDetectLedger(t *testing.T) {
	dir, _, _, r := detectFixture(t)
	if r.code != 1 {
		t.Fatalf("exit %d\nstderr %s", r.code, r.stderr)
	}
	evs := ledgerEvents(t, dir) // ledger show verifies the chain
	det := eventsFor(evs, "content detect")
	if len(det) != 1 {
		t.Fatalf("want one content detect event, got %d", len(det))
	}
	data, _ := det[0]["data"].(map[string]any)
	if data["kind"] != "content_detect" {
		t.Fatalf("content detect event data.kind = %v, want content_detect", data["kind"])
	}
	if data["content_sha256"] != r.json(t)["content_sha256"] {
		t.Fatalf("event must carry the summary: %v", data)
	}
	if got := countsOf(t, data["counts"]); !reflect.DeepEqual(got, countsOf(t, r.json(t)["counts"])) {
		t.Fatalf("event counts %v", got)
	}
	if last := evs[len(evs)-1]; last["command"] != "content detect" {
		t.Fatalf("detect event must be appended last, got %v", last["command"])
	}
	must(t, "", "validate", filepath.Join(dir, "ledger.jsonl"))
}

func TestContentDetectNeedsFindings(t *testing.T) {
	dir := newRun(t, "deep", true) // no claims, no findings verify
	must(t, "", "content put", dir, "--name", "film", "--file", contentFile(t, "items-clean.json"))
	rules := filepath.Join(t.TempDir(), "rules.json")
	os.WriteFile(rules, []byte(`{}`), 0o644)
	r := meta(t, "", "content detect", dir, "--name", "film", "--rules", rules)
	if k := r.errKind(t); k != "precondition" {
		t.Fatalf("kind %q, want precondition", k)
	}
	if !strings.Contains(r.stderr, "findings verify") {
		t.Fatalf("the error must say to run `findings verify` first: %s", r.stderr)
	}
	if _, err := os.Stat(filepath.Join(contentDir(dir, "film"), "detections.jsonl")); err == nil {
		t.Fatal("detections written without findings")
	}
}

// Stale rules must not pass silently: a rule keyed by an id that is no finding is an error listing the ids.
func TestContentDetectUnknownFindingRule(t *testing.T) {
	dir, ids := contentRun(t)
	must(t, "", "content put", dir, "--name", "film", "--file", contentFile(t, "items-clean.json"))
	r := meta(t, "", "content detect", dir, "--name", "film", "--rules", rulesFile(t, "rules-unknown.tmpl.json", ids))
	if k := r.errKind(t); k != "rules_unknown_finding" {
		t.Fatalf("kind %q, want rules_unknown_finding", k)
	}
	for _, id := range []string{"F-000000000000", "F-ffffffffffff"} {
		if !strings.Contains(r.stderr, id) {
			t.Errorf("error must list %s: %s", id, r.stderr)
		}
	}
	if strings.Contains(r.stderr, ids["located_in"]) {
		t.Errorf("a known finding id is listed as unknown: %s", r.stderr)
	}
	if _, err := os.Stat(filepath.Join(contentDir(dir, "film"), "detections.jsonl")); err == nil {
		t.Fatal("detections written despite unknown rule ids")
	}
}

func TestContentDetectBadRegex(t *testing.T) {
	dir, ids := contentRun(t)
	must(t, "", "content put", dir, "--name", "film", "--file", contentFile(t, "items-clean.json"))
	r := meta(t, "", "content detect", dir, "--name", "film", "--rules", rulesFile(t, "rules-badregex.tmpl.json", ids))
	if k := r.errKind(t); k != "usage" {
		t.Fatalf("bad rule regex: kind %q, want usage", k)
	}
	if !strings.Contains(r.stderr, ids["beta_gamma"]) || !strings.Contains(r.stderr, "unit (gamma") {
		t.Fatalf("the error must name the finding id and the pattern: %s", r.stderr)
	}
	r = meta(t, "", "content detect", dir, "--name", "film", "--rules", rulesFile(t, "rules.tmpl.json", ids),
		"--framing", contentFile(t, "framing-bad.json"))
	if k := r.errKind(t); k != "usage" {
		t.Fatalf("bad framing regex: kind %q, want usage", k)
	}
	if !strings.Contains(r.stderr, "story (about") {
		t.Fatalf("the error must name the framing pattern: %s", r.stderr)
	}
	if _, err := os.Stat(filepath.Join(contentDir(dir, "film"), "detections.jsonl")); err == nil {
		t.Fatal("detections written despite a bad regex")
	}
}

func TestContentDetectUsage(t *testing.T) {
	dir, ids := contentRun(t)
	rules := rulesFile(t, "rules.tmpl.json", ids)
	if k := meta(t, "", "content detect", dir, "--name", "film").errKind(t); k != "usage" { // no --rules
		t.Errorf("missing --rules: %q", k)
	}
	if k := meta(t, "", "content detect", dir, "--rules", rules).errKind(t); k != "usage" { // no --name
		t.Errorf("missing --name: %q", k)
	}
	// A set that was never put cannot be detected.
	if r := meta(t, "", "content detect", dir, "--name", "never-put", "--rules", rules); r.code != 2 {
		t.Errorf("detect of a set never put: exit %d, want 2", r.code)
	}
}

// The fact markers live in config ([content] fact_markers), never in code, and are valid RE2.
func TestContentFactMarkersInConfig(t *testing.T) {
	out := must(t, "", "config show").json(t)
	cfg := out["config"].(map[string]any)
	content, ok := cfg["content"].(map[string]any)
	if !ok {
		var keys []string
		for k := range cfg {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("config has no [content] table (tables: %v)", keys)
	}
	fm, ok := content["fact_markers"].([]any)
	if !ok || len(fm) == 0 {
		t.Fatalf("content.fact_markers must be a non-empty list: %v", content["fact_markers"])
	}
	for _, p := range fm {
		if _, err := regexp.Compile("(?i)" + p.(string)); err != nil {
			t.Errorf("fact marker %q: %v", p, err)
		}
	}
}

// ---------------------------------------------------------------------------------------------------
// status

type statusOut struct {
	Name    string            `json:"name"`
	State   string            `json:"state"`
	Reasons []json.RawMessage `json:"reasons"`
}

func contentStatus(t *testing.T, dir, slug string) (statusOut, int) {
	t.Helper()
	r := meta(t, "", "content status", dir, "--name", slug)
	var s statusOut
	if err := json.Unmarshal([]byte(r.stdout), &s); err != nil {
		t.Fatalf("status stdout is not JSON (exit %d): %v\nstdout %s\nstderr %s", r.code, err, r.stdout, r.stderr)
	}
	if s.Reasons == nil {
		t.Fatalf("status reasons must be an array: %s", r.stdout)
	}
	return s, r.code
}

func reasonsMention(s statusOut, word string) bool {
	for _, r := range s.Reasons {
		if strings.Contains(string(r), word) {
			return true
		}
	}
	return false
}

func TestContentStatus(t *testing.T) {
	dir, ids := contentRun(t)
	must(t, "", "content put", dir, "--name", "film", "--file", contentFile(t, "items.json"))

	s, code := contentStatus(t, dir, "film")
	if s.Name != "film" || s.State != "never_detected" || code != 1 {
		t.Fatalf("before detect: %+v exit %d, want never_detected exit 1", s, code)
	}

	rules := rulesFile(t, "rules.tmpl.json", ids)
	meta(t, "", "content detect", dir, "--name", "film", "--rules", rules, "--framing", contentFile(t, "framing.json"))
	fresh := func(when string) {
		t.Helper()
		s, code := contentStatus(t, dir, "film")
		if s.State != "fresh" || code != 0 || len(s.Reasons) != 0 {
			t.Fatalf("%s: %+v exit %d, want fresh exit 0 with no reasons", when, s, code)
		}
	}
	stale := func(when, mention string) {
		t.Helper()
		s, code := contentStatus(t, dir, "film")
		if s.State != "stale" || code != 1 {
			t.Fatalf("%s: %+v exit %d, want stale exit 1", when, s, code)
		}
		if !reasonsMention(s, mention) {
			t.Fatalf("%s: reasons must name %s: %s", when, mention, s.Reasons)
		}
	}
	fresh("right after detect")

	// Stale is decided by hashes, not timestamps: restoring the bytes makes it fresh again.
	cpath := filepath.Join(contentDir(dir, "film"), "content.json")
	orig := readBytes(t, cpath)
	os.WriteFile(cpath, bytes.Replace(orig, []byte("about trust"), []byte("about hope"), 1), 0o644)
	stale("after editing content.json", "content")
	os.WriteFile(cpath, orig, 0o644)
	fresh("after restoring content.json")

	fpath := filepath.Join(dir, "findings.jsonl")
	forig := readBytes(t, fpath)
	first := strings.SplitN(string(forig), "\n", 2)[0]
	extra := strings.Replace(first, `"id":"F-`, `"id":"F-0`, 1) // a new, distinct finding line
	os.WriteFile(fpath, append(append([]byte{}, forig...), []byte(extra+"\n")...), 0o644)
	stale("after appending a finding", "findings")
	os.WriteFile(fpath, forig, 0o644)
	fresh("after restoring findings.jsonl")

	rpath := filepath.Join(contentDir(dir, "film"), "rules.json")
	rorig := readBytes(t, rpath)
	os.WriteFile(rpath, bytes.Replace(rorig, []byte(`unit gamma`), []byte(`unit gamma\\b`), 1), 0o644)
	stale("after changing the rules", "rules")
}

func TestContentStatusUsage(t *testing.T) {
	dir, _ := contentRun(t)
	if k := meta(t, "", "content status", dir).errKind(t); k != "usage" {
		t.Errorf("missing --name: %q", k)
	}
	if k := meta(t, "", "content status", filepath.Join(dir, "nope"), "--name", "film").errKind(t); k != "not_a_run" {
		t.Errorf("not a run: %q", k)
	}
}

// ---------------------------------------------------------------------------------------------------
// report

func TestContentInReport(t *testing.T) {
	dir, ids := contentRun(t)
	// Put "zeta" first so a report in put order would fail the sorted-by-name pin.
	must(t, "", "content put", dir, "--name", "zeta", "--file", contentFile(t, "items-clean.json"))
	must(t, "", "content put", dir, "--name", "alpha", "--file", contentFile(t, "items.json"))
	meta(t, "", "content detect", dir, "--name", "alpha", "--rules", rulesFile(t, "rules.tmpl.json", ids), "--framing", contentFile(t, "framing.json"))

	type set struct {
		Name   string         `json:"name"`
		Items  int            `json:"items"`
		Counts map[string]int `json:"counts"`
		State  string         `json:"state"`
	}
	read := func() []set {
		t.Helper()
		must(t, "", "report", dir)
		var hc struct {
			Content []set `json:"content"`
		}
		readJSON(t, filepath.Join(dir, "how_checked.json"), &hc)
		must(t, "", "validate", filepath.Join(dir, "how_checked.json"))
		return hc.Content
	}
	got := read()
	if len(got) != 2 || got[0].Name != "alpha" || got[1].Name != "zeta" {
		t.Fatalf("how_checked.json content: %+v (want alpha, zeta sorted by name)", got)
	}
	a := got[0]
	if a.Items != 12 || a.State != "fresh" || a.Counts["contested"] != 3 || a.Counts["unsupported"] != 3 || a.Counts["verified"] != 3 ||
		a.Counts["single_source"] != 1 || a.Counts["framing"] != 2 {
		t.Fatalf("alpha: %+v", a)
	}
	if z := got[1]; z.Items != 3 || z.State != "never_detected" {
		t.Fatalf("zeta: %+v", z)
	}

	// A change after detect shows as stale in the next report.
	cpath := filepath.Join(contentDir(dir, "alpha"), "content.json")
	os.WriteFile(cpath, bytes.Replace(readBytes(t, cpath), []byte("about trust"), []byte("about hope"), 1), 0o644)
	if got := read(); got[0].State != "stale" {
		t.Fatalf("after editing alpha: %+v", got[0])
	}
}

// ---------------------------------------------------------------------------------------------------
// validate

func TestContentSetSchema(t *testing.T) {
	// The SPEC names the file; the type name comes from its "title" (schemas/embed.go, internal/schema).
	if _, err := os.Stat(filepath.Join("..", "..", "schemas", "content_set.schema.json")); err != nil {
		t.Fatalf("schemas/content_set.schema.json: %v", err)
	}

	tmp := t.TempDir()
	good := filepath.Join(tmp, "content.json")
	os.WriteFile(good, readBytes(t, contentFile(t, "items.json")), 0o644)
	for _, args := range [][]string{{good}, {good, "--type", "ContentSet"}, {good, "--type", "contentset"}} {
		out := must(t, "", append([]string{"validate"}, args...)...).json(t)
		if out["type"] != "ContentSet" || out["valid"] != true {
			t.Fatalf("validate %v: %v", args, out)
		}
	}
	// items without the optional fields are fine
	clean := filepath.Join(tmp, "clean.json")
	os.WriteFile(clean, readBytes(t, contentFile(t, "items-clean.json")), 0o644)
	if out := must(t, "", "validate", clean, "--type", "ContentSet").json(t); out["valid"] != true {
		t.Fatalf("clean: %v", out)
	}

	// Rules a schema can say; uniqueness, trim and t_end >= t_start are the kernel's (put) checks.
	for _, bad := range []string{"bad/empty.json", "bad/not-array.json", "bad/missing-text.json", "bad/empty-text.json", "bad/t-type.json"} {
		r := meta(t, "", "validate", contentFile(t, bad), "--type", "ContentSet")
		if r.code != 1 {
			t.Errorf("%s: exit %d, want 1 (invalid)\nstdout %s\nstderr %s", bad, r.code, r.stdout, r.stderr)
			continue
		}
		if out := r.json(t); out["valid"] != false || out["type"] != "ContentSet" || len(out["errors"].([]any)) == 0 {
			t.Errorf("%s: %v", bad, out)
		}
	}
	// A wrong-typed field inside an item
	wrong := filepath.Join(tmp, "wrong.json")
	os.WriteFile(wrong, []byte(`[{"id": 7, "text": "x"}]`), 0o644)
	if r := meta(t, "", "validate", wrong, "--type", "ContentSet"); r.code != 1 {
		t.Errorf("numeric id: exit %d, want 1", r.code)
	}

	// The file `content put` stores in a run is inferred as ContentSet by its name.
	dir, _ := contentRun(t)
	must(t, "", "content put", dir, "--name", "film", "--file", contentFile(t, "items.json"))
	if out := must(t, "", "validate", filepath.Join(contentDir(dir, "film"), "content.json")).json(t); out["type"] != "ContentSet" || out["valid"] != true {
		t.Fatalf("stored content.json: %v", out)
	}
}

// ---------------------------------------------------------------------------------------------------
// help

func TestContentHelp(t *testing.T) {
	lines := map[string]string{
		"put":    "meta content put <run_dir> --name <slug> --file <items.json>",
		"detect": "meta content detect <run_dir> --name <slug> --rules <rules.json> [--framing <framing.json>]",
		"status": "meta content status <run_dir> --name <slug>",
	}
	all := must(t, "", "help").stdout
	for sub, line := range lines {
		if !strings.Contains(all, line) {
			t.Errorf("meta help lacks %q", line)
		}
		h := must(t, "", "content "+sub, "--help").stdout
		if !strings.HasPrefix(h, "usage: "+line) {
			t.Errorf("meta content %s --help must start with its usage line, got %q", sub, firstLine(h))
		}
	}
}

func firstLine(s string) string { return strings.SplitN(s, "\n", 2)[0] }
