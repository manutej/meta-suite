// Package content is `meta content`: user-facing content (a film script, a page, a deck) stored inside a run
// as a content set, each item given a verdict against the run's findings, and a freshness check that tells
// later whether those verdicts still describe the current content, findings and rules.
//
// A set lives in <run>/content/<slug>/:
//
//	content.json             the items exactly as given to `content put` (ContentSet)
//	meta.json                {name, items, content_sha256, put_at}
//	rules.json               a byte copy of the --rules file of the last detect
//	detections.jsonl         one Detection per item, in item order (deterministic: no timestamps)
//	detections.summary.json  the hashes the detections were computed from, the counts and detected_at
//
// History (every put and detect) is in the run's ledger, not in files.
package content

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/manutej/meta-suite/next/kernel/internal/findings"
	"github.com/manutej/meta-suite/next/kernel/internal/fsx"
	"github.com/manutej/meta-suite/next/kernel/internal/kerr"
	"github.com/manutej/meta-suite/next/kernel/internal/model"
	"github.com/manutej/meta-suite/next/kernel/internal/norm"
	runs "github.com/manutej/meta-suite/next/kernel/internal/rundir"
	"github.com/manutej/meta-suite/next/kernel/internal/schema"
)

// SchemaType is the type a content set validates as.
const SchemaType = "ContentSet"

// File names inside a set directory, and the run-relative folder holding the sets.
const (
	Dir            = "content"
	ContentFile    = "content.json"
	MetaFile       = "meta.json"
	RulesFile      = "rules.json"
	DetectionsFile = "detections.jsonl"
	SummaryFile    = "detections.summary.json"
)

// Verdicts, in the order the precedence rule tries them.
const (
	Contested    = "contested"
	Verified     = "verified"
	SingleSource = "single_source"
	Framing      = "framing"
	Unsupported  = "unsupported"
)

// Verdicts lists every verdict; counts always carry all of them.
var Verdicts = []string{Contested, Verified, SingleSource, Framing, Unsupported}

// States reported by Status.
const (
	Fresh         = "fresh"
	Stale         = "stale"
	NeverDetected = "never_detected"
)

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// CheckSlug returns a usage error unless name is a valid set slug.
func CheckSlug(name string) error {
	if !slugRe.MatchString(name) {
		return kerr.New("usage", "--name %q is not a valid slug: 1 to 64 characters of a-z, 0-9 and '-', not starting with '-' (e.g. film-script)", name)
	}
	return nil
}

// setRel is the run-relative path of a file in set name.
func setRel(name, file string) string { return path.Join(Dir, name, file) }

// Item is one entry of a content set.
type Item struct {
	ID      *string  `json:"id"`
	Section *string  `json:"section"`
	TStart  *float64 `json:"t_start"`
	TEnd    *float64 `json:"t_end"`
	Text    string   `json:"text"`
}

// ItemID is the id of the item at 0-based index i: its own, or c-%04d of its 1-based position.
func ItemID(it Item, i int) string {
	if it.ID != nil {
		return *it.ID
	}
	return generatedID(i)
}

func generatedID(i int) string { return fmt.Sprintf("c-%04d", i+1) }

// Check validates a content set document: the ContentSet schema, then the rules a schema cannot state (text
// non-empty after trimming, ids unique across given and generated ids, t_end >= t_start). It returns the
// errors (sorted; none when valid) and, when valid, the decoded items.
func Check(doc []byte) ([]schema.Error, []Item, error) {
	errs, err := schema.Validate(SchemaType, doc)
	if err != nil {
		return nil, nil, kerr.Wrap("internal", err)
	}
	if len(errs) > 0 {
		return errs, nil, nil
	}
	var items []Item
	if err := json.Unmarshal(doc, &items); err != nil {
		return nil, nil, kerr.Wrap("internal", err) // the schema accepted it, so this is a kernel fault
	}
	bad := func(loc, rule, msg string) {
		errs = append(errs, schema.Error{InstanceLocation: loc, KeywordLocation: "kernel/content/" + rule, Message: msg})
	}
	given := map[string]bool{}
	for _, it := range items {
		if it.ID != nil {
			given[*it.ID] = true
		}
	}
	seen := map[string]int{}
	for i, it := range items {
		at := fmt.Sprintf("/%d", i)
		if strings.TrimSpace(it.Text) == "" {
			bad(at+"/text", "text_blank", "text is only whitespace; every item needs words")
		}
		if it.ID != nil {
			if first, dup := seen[*it.ID]; dup {
				bad(at+"/id", "id_unique", fmt.Sprintf("id %q is already used by item %d; ids must be unique", *it.ID, first))
			} else {
				seen[*it.ID] = i
			}
		} else if g := generatedID(i); given[g] {
			bad(at, "id_unique", fmt.Sprintf("this item has no id, so it is named %q by its position, but another item already has that id; give it an id", g))
		}
		if it.TStart != nil && it.TEnd != nil && *it.TEnd < *it.TStart {
			bad(at+"/t_end", "t_order", fmt.Sprintf("t_end %v is before t_start %v", *it.TEnd, *it.TStart))
		}
	}
	schema.Sort(errs)
	if len(errs) > 0 {
		return errs, nil, nil
	}
	return nil, items, nil
}

// Meta is meta.json.
type Meta struct {
	Name          string `json:"name"`
	Items         int    `json:"items"`
	ContentSHA256 string `json:"content_sha256"`
	PutAt         string `json:"put_at"`
}

// PutResult is printed by `meta content put`.
type PutResult struct {
	Name          string `json:"name"`
	Items         int    `json:"items"`
	ContentSHA256 string `json:"content_sha256"`
	Path          string `json:"path"`
}

// Rejection is printed (exit 1) when the items break a ContentSet rule.
type Rejection struct {
	Valid  bool           `json:"valid"`
	Errors []schema.Error `json:"errors"`
}

// Put stores doc, unchanged, as set name, replacing an earlier set of that name. A doc that breaks a rule is
// returned as a Rejection and nothing is written.
func Put(r *runs.Run, name string, doc []byte) (*PutResult, *Rejection, error) {
	if err := CheckSlug(name); err != nil {
		return nil, nil, err
	}
	errs, items, err := Check(doc)
	if err != nil {
		return nil, nil, err
	}
	if len(errs) > 0 {
		return nil, &Rejection{Valid: false, Errors: errs}, nil
	}
	sum := fsx.SHA256(doc)
	if err := fsx.WriteAtomic(r.Path(setRel(name, ContentFile)), doc); err != nil {
		return nil, nil, kerr.Wrap("io", err)
	}
	m := Meta{Name: name, Items: len(items), ContentSHA256: sum, PutAt: runs.Stamp(runs.Now())}
	if err := fsx.WriteJSON(r.Path(setRel(name, MetaFile)), m); err != nil {
		return nil, nil, kerr.Wrap("io", err)
	}
	return &PutResult{Name: name, Items: len(items), ContentSHA256: sum, Path: r.Path(setRel(name, ContentFile))}, nil, nil
}

// Params are the config values detect uses.
type Params struct {
	FactMarkers   []string // config content.fact_markers (RE2, case-insensitive)
	StripPrefixes []string // config independence.strip_prefixes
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

// rule is one compiled rule pattern for a finding.
type rule struct {
	findingID string
	re        *regexp.Regexp
}

// Detect gives every item of set name a verdict against the run's findings and writes detections.jsonl,
// the rules copy and detections.summary.json. rulesDoc is the --rules file's bytes; framingDoc the
// --framing file's bytes, or nil.
func Detect(r *runs.Run, p Params, name string, rulesDoc, framingDoc []byte) (*DetectResult, error) {
	if err := CheckSlug(name); err != nil {
		return nil, err
	}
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
	findingsDoc, all, err := loadFindings(r)
	if err != nil {
		return nil, err
	}
	contested, err := disagreementFindings(r)
	if err != nil {
		return nil, err
	}
	rules, err := compileRules(rulesDoc, all)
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

	byID := map[string]model.Finding{}
	for _, f := range all {
		byID[f.ID] = f
	}
	counts := map[string]int{}
	for _, v := range Verdicts {
		counts[v] = 0
	}
	dets := make([]Detection, 0, len(items))
	blocking := []Blocking{}
	for i, it := range items {
		d := Detection{ID: ItemID(it, i), Section: it.Section, TStart: it.TStart, TEnd: it.TEnd, Text: it.Text,
			FindingIDs: []string{}, IndependentPublishers: []string{}}
		matched := map[string]bool{}
		for _, ru := range rules {
			if !matched[ru.findingID] && ru.re.MatchString(it.Text) {
				matched[ru.findingID] = true
			}
		}
		pubs := map[string]bool{}
		for id := range matched {
			d.FindingIDs = append(d.FindingIDs, id)
			for _, k := range byID[id].IndependenceKeys {
				pubs[norm.IndependenceKey(k, p.StripPrefixes)] = true
			}
		}
		for k := range pubs {
			d.IndependentPublishers = append(d.IndependentPublishers, k)
		}
		sort.Strings(d.FindingIDs)
		sort.Strings(d.IndependentPublishers)
		d.Verdict = verdict(d.FindingIDs, byID, contested, it.Text, framing, markers)
		counts[d.Verdict]++
		if d.Verdict == Unsupported || d.Verdict == Contested {
			blocking = append(blocking, Blocking{ID: d.ID, Verdict: d.Verdict, Text: d.Text})
		}
		dets = append(dets, d)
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

// verdict applies the precedence rule: matched findings (contested > verified > single_source), then a
// framing pattern, then a fact marker (unsupported), else framing.
func verdict(ids []string, byID map[string]model.Finding, contested map[string]bool, text string, framing, markers []*regexp.Regexp) string {
	if len(ids) > 0 {
		anyVerified := false
		for _, id := range ids {
			f := byID[id]
			if contested[id] || f.Confidence == "contested" {
				return Contested
			}
			anyVerified = anyVerified || f.Kind == "verified"
		}
		if anyVerified {
			return Verified
		}
		return SingleSource
	}
	if anyMatch(framing, text) {
		return Framing
	}
	if anyMatch(markers, text) {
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

func readSetContent(r *runs.Run, name string) ([]byte, error) {
	doc, err := os.ReadFile(r.Path(setRel(name, ContentFile)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, kerr.New("precondition", "no content set %q in %s; store it first with `meta content put %s --name %s --file <items.json>`",
			name, r.Dir, r.Dir, name)
	}
	if err != nil {
		return nil, kerr.Wrap("io", err)
	}
	return doc, nil
}

// loadFindings reads findings.jsonl: its bytes (for the hash) and its findings.
func loadFindings(r *runs.Run) ([]byte, []model.Finding, error) {
	doc, err := os.ReadFile(r.Path(runs.FindingsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, kerr.New("precondition", "%s is missing in %s: run `meta findings verify %s` first", runs.FindingsFile, r.Dir, r.Dir)
	}
	if err != nil {
		return nil, nil, kerr.Wrap("io", err)
	}
	var out []model.Finding
	for n, line := range bytes.Split(doc, []byte("\n")) {
		if line = bytes.TrimSpace(line); len(line) == 0 {
			continue
		}
		var f model.Finding
		if err := json.Unmarshal(line, &f); err != nil {
			return nil, nil, kerr.New("invalid_json", "%s line %d: %v (run `meta findings verify` again)", runs.FindingsFile, n+1, err)
		}
		out = append(out, f)
	}
	return doc, out, nil
}

// disagreementFindings returns the ids of findings on a side of a disagreement in conflicts.json. (Findings
// verify also marks them confidence "contested"; reading both keeps the verdict right if either is present.)
func disagreementFindings(r *runs.Run) (map[string]bool, error) {
	out := map[string]bool{}
	if !r.Exists(runs.ConflictsFile) {
		return out, nil
	}
	var cf findings.Conflicts
	if err := r.ReadJSONFile(runs.ConflictsFile, &cf); err != nil {
		return nil, err
	}
	for _, c := range cf.Conflicts {
		if c.Kind != findings.KindDisagreement {
			continue
		}
		for _, s := range c.Sides {
			out[s.FindingID] = true
		}
	}
	return out, nil
}

// compileRules parses {"<finding id>": ["<RE2>", ...]} and compiles every pattern case-insensitively, in
// finding-id order. Every id must be a finding of the run (stale rules must not pass silently).
func compileRules(doc []byte, all []model.Finding) ([]rule, error) {
	var raw map[string][]string
	if err := json.Unmarshal(doc, &raw); err != nil || raw == nil {
		return nil, kerr.New("invalid_json", `--rules must be a JSON object {"<finding id>": ["<regex>", ...]}: %v`, errOrNull(err))
	}
	known := map[string]bool{}
	for _, f := range all {
		known[f.ID] = true
	}
	ids := make([]string, 0, len(raw))
	var unknown []string
	for id := range raw {
		ids = append(ids, id)
		if !known[id] {
			unknown = append(unknown, id)
		}
	}
	sort.Strings(ids)
	sort.Strings(unknown)
	if len(unknown) > 0 {
		return nil, kerr.New("rules_unknown_finding", "--rules names %d finding id(s) that are not in %s: %s; update the rules to the current findings (`meta findings verify` may have changed them)",
			len(unknown), runs.FindingsFile, strings.Join(unknown, ", ")).With(map[string]any{"unknown": unknown})
	}
	var out []rule
	for _, id := range ids {
		for _, pat := range raw[id] {
			if pat == "" {
				return nil, kerr.New("usage", "--rules: finding %s has an empty pattern, which would match every line; remove it", id)
			}
			re, err := regexp.Compile("(?i)" + pat)
			if err != nil {
				return nil, kerr.New("usage", "--rules: finding %s: pattern %q is not valid RE2: %v", id, pat, err)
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
		if pat == "" {
			return nil, kerr.New("usage", "--framing has an empty pattern, which would mark every line as framing; remove it")
		}
		re, err := regexp.Compile("(?i)" + pat)
		if err != nil {
			return nil, kerr.New("usage", "--framing: pattern %q is not valid RE2: %v", pat, err)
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
		if err != nil {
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

// StatusResult is printed by `meta content status`.
type StatusResult struct {
	Name    string   `json:"name"`
	State   string   `json:"state"`
	Reasons []string `json:"reasons"`
}

// Status says whether set name's detections still match its content, the run's findings and the rules copy:
// fresh when all three hash as recorded at detect time, stale (with a reason per changed or missing input)
// otherwise, and never_detected when the set has no detections.summary.json.
func Status(r *runs.Run, name string) (*StatusResult, error) {
	if err := CheckSlug(name); err != nil {
		return nil, err
	}
	if !r.Exists(setRel(name, ContentFile)) && !r.Exists(setRel(name, MetaFile)) {
		_, err := readSetContent(r, name) // the "store it first" error
		return nil, err
	}
	res := &StatusResult{Name: name, Reasons: []string{}}
	var s Summary
	if err := fsx.ReadJSON(r.Path(setRel(name, SummaryFile)), &s); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, kerr.New("invalid_json", "%s: %v; run `meta content detect` again", setRel(name, SummaryFile), err)
		}
		res.State = NeverDetected
		res.Reasons = append(res.Reasons, "no detections yet: run `meta content detect "+r.Dir+" --name "+name+" --rules <rules.json>`")
		return res, nil
	}
	check := func(rel, label, want string) {
		b, err := os.ReadFile(r.Path(rel))
		switch {
		case err != nil:
			res.Reasons = append(res.Reasons, fmt.Sprintf("%s (%s) cannot be read since detect: %v", label, rel, err))
		case fsx.SHA256(b) != want:
			res.Reasons = append(res.Reasons, fmt.Sprintf("%s (%s) changed since detect at %s", label, rel, s.DetectedAt))
		}
	}
	check(setRel(name, ContentFile), "content", s.ContentSHA256)
	check(runs.FindingsFile, "findings", s.FindingsSHA256)
	check(setRel(name, RulesFile), "rules", s.RulesSHA256)
	res.State = Fresh
	if len(res.Reasons) > 0 {
		res.State = Stale
	}
	return res, nil
}

// SetReport is one content set's line in how_checked.json.
type SetReport struct {
	Name   string         `json:"name"`
	Items  int            `json:"items"`
	Counts map[string]int `json:"counts"`
	State  string         `json:"state"`
}

// Report lists every content set of the run, sorted by name, with its item count (as recorded at put), the
// counts of its last detect ({} when never detected) and its state.
func Report(r *runs.Run) ([]SetReport, error) {
	out := []SetReport{}
	entries, err := os.ReadDir(r.Path(Dir))
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, kerr.Wrap("io", err)
	}
	for _, e := range entries { // os.ReadDir sorts by name
		if !e.IsDir() || CheckSlug(e.Name()) != nil || !r.Exists(setRel(e.Name(), MetaFile)) {
			continue
		}
		var m Meta
		if err := r.ReadJSONFile(setRel(e.Name(), MetaFile), &m); err != nil {
			return nil, err
		}
		st, err := Status(r, e.Name())
		if err != nil {
			return nil, err
		}
		sr := SetReport{Name: e.Name(), Items: m.Items, Counts: map[string]int{}, State: st.State}
		if st.State != NeverDetected {
			var s Summary
			if err := r.ReadJSONFile(setRel(e.Name(), SummaryFile), &s); err != nil {
				return nil, err
			}
			for k, v := range s.Counts {
				sr.Counts[k] = v
			}
		}
		out = append(out, sr)
	}
	return out, nil
}
