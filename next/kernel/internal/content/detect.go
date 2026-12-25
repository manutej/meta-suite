package content

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/manutej/meta-suite/next/kernel/internal/findings"
	"github.com/manutej/meta-suite/next/kernel/internal/fsx"
	"github.com/manutej/meta-suite/next/kernel/internal/kerr"
	"github.com/manutej/meta-suite/next/kernel/internal/model"
	runs "github.com/manutej/meta-suite/next/kernel/internal/rundir"
)

// Params are the config values detect uses.
type Params struct {
	FactMarkers []string // config content.fact_markers (RE2, case-insensitive)
}

// Detection is one line of detections.jsonl.
type Detection struct {
	ID                    string   `json:"id"`
	Section               *string  `json:"section"`
	TStart                *float64 `json:"t_start"`
	TEnd                  *float64 `json:"t_end"`
	Text                  string   `json:"text"`
	Verdict               string   `json:"verdict"`
	FindingIDs            []string `json:"finding_ids"`
	IndependentPublishers []string `json:"independent_publishers"`
}

// Summary is detections.summary.json.
type Summary struct {
	Name           string         `json:"name"`
	ContentSHA256  string         `json:"content_sha256"`
	FindingsSHA256 string         `json:"findings_sha256"`
	RulesSHA256    string         `json:"rules_sha256"`
	Counts         map[string]int `json:"counts"`
	DetectedAt     string         `json:"detected_at"`
}

// Blocking is an item whose verdict fails the check (unsupported or contested).
type Blocking struct {
	ID      string `json:"id"`
	Verdict string `json:"verdict"`
	Text    string `json:"text"`
}

// DetectResult is printed by `meta content detect`: the summary plus the blocking items in item order.
type DetectResult struct {
	Summary
	Blocking []Blocking `json:"blocking"`
}

// Detect gives every item of set name a verdict against the run's findings, writes the rules copy,
// detections.jsonl and detections.summary.json, and calls record (the ledger append), all under the set's
// lock. rulesDoc is the --rules file's bytes; framingDoc the --framing file's bytes, or nil. An error from
// record is returned unchanged.
func Detect(r *runs.Run, p Params, name string, rulesDoc, framingDoc []byte, record func(*DetectResult) error) (*DetectResult, error) {
	if err := CheckSlug(name); err != nil {
		return nil, err
	}
	if err := checkSetDirs(r, name); err != nil {
		return nil, err
	}
	if !r.Exists(setRel(name, ContentFile)) { // before the lock, so detecting a set never put creates nothing
		return nil, errNoSet(r, name)
	}
	var res *DetectResult
	err := withLock(r, name, func() error {
		var err error
		if res, err = detect(r, p, name, rulesDoc, framingDoc); err != nil {
			return err
		}
		return record(res)
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// detect is Detect's body, run under the set's lock.
func detect(r *runs.Run, p Params, name string, rulesDoc, framingDoc []byte) (*DetectResult, error) {
	doc, err := readSetContent(r, name)
	if err != nil {
		return nil, err
	}
	errs, items, err := Check(doc)
	if err != nil {
		return nil, err
	}
	if len(errs) > 0 {
		return nil, kerr.New("precondition", "%s no longer validates as %s (edited after `meta content put`?); fix it and put it again",
			setRel(name, ContentFile), SchemaType).With(map[string]any{"errors": errs})
	}
	findingsDoc, ix, err := loadFindings(r)
	if err != nil {
		return nil, err
	}
	m, err := newMatcher(r, p, rulesDoc, framingDoc, ix)
	if err != nil {
		return nil, err
	}

	dets := make([]Detection, len(items))
	counts := map[string]int{}
	for _, v := range Verdicts {
		counts[v] = 0
	}
	blocking := []Blocking{}
	for i, it := range items {
		d := m.detect(ItemID(it, i), it, ix)
		dets[i] = d
		counts[d.Verdict]++
		if Blocks(d.Verdict) {
			blocking = append(blocking, Blocking{ID: d.ID, Verdict: d.Verdict, Text: d.Text})
		}
	}

	// The summary is written last: it is what Status trusts, so an interrupted detect reads as stale.
	if err := fsx.WriteAtomic(r.Path(setRel(name, RulesFile)), rulesDoc); err != nil {
		return nil, kerr.Wrap("io", err)
	}
	if err := fsx.WriteJSONL(r.Path(setRel(name, DetectionsFile)), dets); err != nil {
		return nil, kerr.Wrap("io", err)
	}
	s := Summary{Name: name, ContentSHA256: fsx.SHA256(doc), FindingsSHA256: fsx.SHA256(findingsDoc), RulesSHA256: fsx.SHA256(rulesDoc),
		Counts: counts, DetectedAt: runs.Stamp(runs.Now())}
	if err := fsx.WriteJSON(r.Path(setRel(name, SummaryFile)), s); err != nil {
		return nil, kerr.Wrap("io", err)
	}
	return &DetectResult{Summary: s, Blocking: blocking}, nil
}

// findingIndex is what a verdict needs to know about the run's findings.
type findingIndex struct {
	byID      map[string]model.Finding
	contested map[string]bool // a side of a disagreement in conflicts.json
}

// isContested: confidence "contested" or a side of a disagreement. Findings verify sets both together;
// reading both keeps the verdict right if only one is present.
func (ix findingIndex) isContested(id string) bool {
	return ix.contested[id] || ix.byID[id].Confidence == "contested"
}

// loadFindings reads findings.jsonl (its bytes, for the hash, and its findings) and the disagreements of
// conflicts.json.
func loadFindings(r *runs.Run) ([]byte, findingIndex, error) {
	ix := findingIndex{byID: map[string]model.Finding{}, contested: map[string]bool{}}
	doc, err := os.ReadFile(r.Path(runs.FindingsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ix, kerr.New("precondition", "%s is missing in %s: run `meta findings verify %s` first", runs.FindingsFile, r.Dir, r.Dir)
	}
	if err != nil {
		return nil, ix, kerr.Wrap("io", err)
	}
	for n, line := range bytes.Split(doc, []byte("\n")) {
		if line = bytes.TrimSpace(line); len(line) == 0 {
			continue
		}
		var f model.Finding
		if err := json.Unmarshal(line, &f); err != nil {
			return nil, ix, kerr.New("invalid_json", "%s line %d: %v (run `meta findings verify` again)", runs.FindingsFile, n+1, err)
		}
		ix.byID[f.ID] = f
	}
	if r.Exists(runs.ConflictsFile) {
		var cf findings.Conflicts
		if err := r.ReadJSONFile(runs.ConflictsFile, &cf); err != nil {
			return nil, ix, err
		}
		for _, c := range cf.Conflicts {
			if c.Kind != findings.KindDisagreement {
				continue
			}
			for _, s := range c.Sides {
				ix.contested[s.FindingID] = true
			}
		}
	}
	return doc, ix, nil
}

// rule is one compiled rule pattern for a finding.
type rule struct {
	findingID string
	re        *regexp.Regexp
}

// matcher holds every compiled pattern of one detect: each is compiled once per invocation.
type matcher struct {
	rules   []rule
	framing []*regexp.Regexp
	markers []*regexp.Regexp
}

func newMatcher(r *runs.Run, p Params, rulesDoc, framingDoc []byte, ix findingIndex) (*matcher, error) {
	rules, err := compileRules(rulesDoc, ix)
	if err != nil {
		return nil, err
	}
	framing, err := compileFraming(framingDoc)
	if err != nil {
		return nil, err
	}
	markers, err := factMarkers(r, p.FactMarkers)
	if err != nil {
		return nil, err
	}
	return &matcher{rules: rules, framing: framing, markers: markers}, nil
}

// detect gives one item its Detection.
func (m *matcher) detect(id string, it Item, ix findingIndex) Detection {
	matched := map[string]bool{}
	for _, ru := range m.rules {
		if !matched[ru.findingID] && ru.re.MatchString(it.Text) {
			matched[ru.findingID] = true
		}
	}
	ids := sortedKeys(matched)
	// The findings' own independence keys, as `findings verify` normalised them: normalising again is not
	// idempotent and could merge publishers the findings count apart.
	pubs := map[string]bool{}
	for _, fid := range ids {
		for _, k := range ix.byID[fid].IndependenceKeys {
			pubs[k] = true
		}
	}
	return Detection{ID: id, Section: it.Section, TStart: it.TStart, TEnd: it.TEnd, Text: it.Text,
		Verdict: verdict(ids, ix, anyMatch(m.framing, it.Text), anyMatch(m.markers, it.Text)), FindingIDs: ids,
		IndependentPublishers: sortedKeys(pubs)}
}

// verdict applies the precedence rule: matched findings (contested > verified > single_source), then a
// framing pattern, then a fact marker (unsupported), else framing.
func verdict(ids []string, ix findingIndex, framing, factMarker bool) string {
	if len(ids) > 0 {
		v := SingleSource
		for _, id := range ids {
			if ix.isContested(id) {
				return Contested
			}
			if ix.byID[id].Kind == "verified" {
				v = Verified
			}
		}
		return v
	}
	switch {
	case framing:
		return Framing
	case factMarker:
		return Unsupported
	}
	return Framing
}

func anyMatch(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// sortedKeys returns the keys of m, sorted; never nil, so JSON gets [] rather than null.
func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// compilePattern compiles one caller pattern case-insensitively. An empty pattern is refused: it would match
// every line. where names the pattern's place for the error ("--framing", "--rules: finding F-…").
func compilePattern(where, pat string) (*regexp.Regexp, error) {
	if pat == "" {
		return nil, kerr.New("usage", "%s has an empty pattern, which would match every line; remove it", where)
	}
	re, err := regexp.Compile("(?i)" + pat)
	if err != nil {
		return nil, kerr.New("usage", "%s: pattern %q is not valid RE2: %v", where, pat, err)
	}
	return re, nil
}

// compileRules parses {"<finding id>": ["<RE2>", ...]} and compiles every pattern, in finding-id order.
// Every id must be a finding of the run: stale rules must not pass silently.
func compileRules(doc []byte, ix findingIndex) ([]rule, error) {
	var raw map[string][]string
	if err := json.Unmarshal(doc, &raw); err != nil || raw == nil {
		return nil, kerr.New("invalid_json", `--rules must be a JSON object {"<finding id>": ["<regex>", ...]}: %v`, errOrNull(err))
	}
	var unknown []string
	for id := range raw {
		if _, ok := ix.byID[id]; !ok {
			unknown = append(unknown, id)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, kerr.New("rules_unknown_finding", "--rules names %d finding id(s) that are not in %s: %s; update the rules to the current findings (`meta findings verify` may have changed them)",
			len(unknown), runs.FindingsFile, strings.Join(unknown, ", ")).With(map[string]any{"unknown": unknown})
	}
	ids := make([]string, 0, len(raw))
	for id := range raw {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []rule
	for _, id := range ids {
		for _, pat := range raw[id] {
			re, err := compilePattern("--rules: finding "+id, pat)
			if err != nil {
				return nil, err
			}
			out = append(out, rule{findingID: id, re: re})
		}
	}
	return out, nil
}

// compileFraming parses {"patterns": ["<RE2>", ...]}; nil doc means no framing patterns.
func compileFraming(doc []byte) ([]*regexp.Regexp, error) {
	if doc == nil {
		return nil, nil
	}
	var fr struct {
		Patterns *[]string `json:"patterns"`
	}
	if err := json.Unmarshal(doc, &fr); err != nil || fr.Patterns == nil {
		return nil, kerr.New("invalid_json", `--framing must be a JSON object {"patterns": ["<regex>", ...]}: %v`, errOrNull(err))
	}
	var out []*regexp.Regexp
	for _, pat := range *fr.Patterns {
		re, err := compilePattern("--framing", pat)
		if err != nil {
			return nil, err
		}
		out = append(out, re)
	}
	return out, nil
}

// factMarkers compiles the configured markers plus the brief's targets as case-insensitive literals.
func factMarkers(r *runs.Run, patterns []string) ([]*regexp.Regexp, error) {
	var out []*regexp.Regexp
	for _, pat := range patterns {
		re, err := regexp.Compile("(?i)" + pat)
		if err != nil { // config.Parse already rejects these; kept for callers that build Params by hand
			return nil, kerr.New("config", "content.fact_markers: %q: %v", pat, err)
		}
		out = append(out, re)
	}
	var brief struct {
		Targets []string `json:"targets"`
	}
	if r.Exists(runs.BriefFile) {
		if err := r.ReadJSONFile(runs.BriefFile, &brief); err != nil {
			return nil, err
		}
	}
	for _, t := range brief.Targets {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, regexp.MustCompile("(?i)"+regexp.QuoteMeta(t)))
		}
	}
	return out, nil
}

func errOrNull(err error) string {
	if err != nil {
		return err.Error()
	}
	return "got null"
}
