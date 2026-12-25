// Package report builds how_checked.json (`meta report`): a plain-language account of how a run was
// checked, built ONLY from recorded gate results (run.json gate_results) and counts computed from the run's
// files. It never re-judges anything. A gate with no recorded result is "unchecked" with the reason; a gate
// whose inputs changed after it ran is reported "stale" (and counted as unchecked).
package report

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/manutej/meta-suite/next/kernel/internal/claims"
	"github.com/manutej/meta-suite/next/kernel/internal/config"
	"github.com/manutej/meta-suite/next/kernel/internal/content"
	"github.com/manutej/meta-suite/next/kernel/internal/findings"
	"github.com/manutej/meta-suite/next/kernel/internal/fsx"
	"github.com/manutej/meta-suite/next/kernel/internal/graph"
	"github.com/manutej/meta-suite/next/kernel/internal/ledger"
	"github.com/manutej/meta-suite/next/kernel/internal/model"
	"github.com/manutej/meta-suite/next/kernel/internal/norm"
	runs "github.com/manutej/meta-suite/next/kernel/internal/rundir"
	"github.com/manutej/meta-suite/next/kernel/internal/schema"
)

// Gate is one gate's line in how_checked.json.
type Gate struct {
	Gate    string   `json:"gate"`
	Name    string   `json:"name"`
	Status  string   `json:"status"` // passed | failed | unchecked
	Reason  string   `json:"reason,omitempty"`
	At      string   `json:"at,omitempty"`
	Summary string   `json:"summary,omitempty"`
	Files   []string `json:"files,omitempty"`
}

// Counts are the run's numbers.
type Counts struct {
	Claims             int            `json:"claims"`
	Sources            int            `json:"sources"`
	IndependentSources int            `json:"independent_sources"`
	RegionsPlanned     int            `json:"regions_planned"`
	RegionsGathered    int            `json:"regions_gathered"`
	RegionsNotGathered []string       `json:"regions_not_gathered"`
	ClaimsByRegion     map[string]int `json:"claims_by_region"`
	Findings           int            `json:"findings"`
	Verified           int            `json:"verified"`
	SingleSource       int            `json:"single_source"`
	Contested          int            `json:"contested_findings"`
	Conflicts          int            `json:"conflicts"`
	ChangedOverTime    int            `json:"changed_over_time"`
	SharedEntities     int            `json:"shared_entities"`
	RegionsCombined    *bool          `json:"regions_combined"`
	UnitConversions    int            `json:"unit_conversions"`
	DatedClaims        int            `json:"dated_claims"`
	RetractedClaims    int            `json:"retracted_claims"`
	Deviations         int            `json:"deviations"`
	DeviationsByStage  map[string]int `json:"deviations_by_stage"`
}

// Deviation is one recorded departure from an op (D-080), listed for reviewers to skim.
type Deviation struct {
	Seq   int    `json:"seq"`
	At    string `json:"at"`
	Stage string `json:"stage"`
	Note  string `json:"note"`
}

// Source is one entry of the sources list.
type Source struct {
	Locator     string   `json:"locator"`
	Publisher   string   `json:"publisher"`
	RetrievedAt string   `json:"retrieved_at"`
	ClaimIDs    []string `json:"claim_ids"`
}

// HowChecked is how_checked.json.
type HowChecked struct {
	RunID          string              `json:"run_id"`
	GeneratedAt    string              `json:"generated_at"`
	Mode           string              `json:"mode"`
	Kernel         string              `json:"kernel"`
	ConfigHash     string              `json:"config_hash"`
	SpecHash       string              `json:"spec_hash,omitempty"`
	SchemaVersion  string              `json:"schema_version"`
	Rule           string              `json:"rule"`
	MinIndependent int                 `json:"min_independent"`
	Counts         Counts              `json:"counts"`
	Gates          []Gate              `json:"gates"`
	GatesPassed    int                 `json:"gates_passed"`
	GatesFailed    int                 `json:"gates_failed"`
	GatesUnchecked int                 `json:"gates_unchecked"`
	Summary        []string            `json:"summary"`
	Limits         []string            `json:"limits"`
	Deviations     []Deviation         `json:"deviations"`
	Retractions    []model.Retraction  `json:"retractions"`
	Sources        []Source            `json:"sources"`
	Content        []content.SetReport `json:"content"`
}

var gateNames = map[string]string{
	"G1": "Every record matches its declared format",
	"G2": "Every statement traces to a named source, and independent sources really differ",
	"G3": "Overlapping parts of the research agree with each other",
	"G4": "Answers built from parts match the answer to the whole question",
	"G5": "The plan still matches what was asked",
	"G6": "No internal jargon reaches the reader",
	"G7": "The page renders, reads and works on phone and desktop",
}

// Build computes how_checked.json for a run. dated_claims counts claims with dated content (graph.Dated: an
// as_of or an ISO date as value or object, D-087); retracted claims are listed, and counted nowhere else.
// content lists the run's content sets (`meta content`) with their last detect counts and freshness; each
// set also adds a summary sentence and its limits (unsupported or contested lines, stale or never checked).
func Build(r *runs.Run, cfg *config.Config) (*HowChecked, error) {
	strip := cfg.Independence.StripPrefixes
	hc := &HowChecked{
		RunID: r.Record.RunID, GeneratedAt: runs.Stamp(runs.Now()), Mode: r.Record.Mode, Kernel: r.Record.Kernel,
		ConfigHash: r.Record.ConfigHash, SpecHash: currentSpecHash(r), SchemaVersion: r.Record.SchemaVersion, MinIndependent: cfg.Lens.Pullback.MinIndependent,
		Rule:  findings.Rule(cfg.Lens.Pullback.MinIndependent, cfg.Lens.Pullback.AsOfWindow),
		Gates: []Gate{}, Summary: []string{}, Limits: []string{}, Sources: []Source{}, Retractions: []model.Retraction{},
	}
	c := &hc.Counts
	c.ClaimsByRegion = map[string]int{}
	c.RegionsNotGathered = []string{}

	var all []model.Claim
	if r.Exists(runs.ClaimsFile) {
		var err error
		if all, err = claims.Load(r); err != nil {
			return nil, err
		}
	}
	srcs := map[string]*Source{}
	keys := map[string]bool{}
	for _, cl := range all {
		c.ClaimsByRegion[cl.Region]++
		keys[norm.IndependenceKey(cl.Source.IndependenceKey, strip)] = true
		s := srcs[cl.Source.Locator]
		if s == nil {
			s = &Source{Locator: cl.Source.Locator, Publisher: norm.IndependenceKey(cl.Source.IndependenceKey, strip), RetrievedAt: cl.Source.RetrievedAt}
			srcs[cl.Source.Locator] = s
		}
		if cl.Source.RetrievedAt < s.RetrievedAt {
			s.RetrievedAt = cl.Source.RetrievedAt
		}
		s.ClaimIDs = append(s.ClaimIDs, cl.ID)
		if cl.Normalized != nil {
			c.UnitConversions++
		}
		if graph.Dated(cl) {
			c.DatedClaims++
		}
	}
	c.Claims, c.Sources, c.IndependentSources = len(all), len(srcs), len(keys)
	for _, s := range srcs {
		sort.Strings(s.ClaimIDs)
		hc.Sources = append(hc.Sources, *s)
	}
	sort.Slice(hc.Sources, func(i, j int) bool {
		if hc.Sources[i].Publisher != hc.Sources[j].Publisher {
			return hc.Sources[i].Publisher < hc.Sources[j].Publisher
		}
		return hc.Sources[i].Locator < hc.Sources[j].Locator
	})

	var cover struct {
		Regions []struct {
			ID string `json:"id"`
		} `json:"regions"`
	}
	if r.Exists(runs.CoverFile) {
		if err := r.ReadJSONFile(runs.CoverFile, &cover); err != nil {
			return nil, err
		}
	}
	c.RegionsPlanned = len(cover.Regions)
	for _, reg := range cover.Regions {
		if c.ClaimsByRegion[reg.ID] > 0 {
			c.RegionsGathered++
		} else {
			c.RegionsNotGathered = append(c.RegionsNotGathered, reg.ID)
		}
	}
	sort.Strings(c.RegionsNotGathered)

	if r.Exists(runs.FindingsFile) {
		lines, err := fsx.ReadLines(r.Path(runs.FindingsFile))
		if err != nil {
			return nil, err
		}
		for _, l := range lines {
			var f model.Finding
			if err := json.Unmarshal(l.Raw, &f); err != nil {
				return nil, fmt.Errorf("%s line %d: %w", runs.FindingsFile, l.N, err)
			}
			c.Findings++
			switch f.Kind {
			case "verified":
				c.Verified++
			case "single_source":
				c.SingleSource++
			}
			if f.Confidence == "contested" {
				c.Contested++
			}
		}
	}
	if r.Exists(runs.ConflictsFile) {
		var cf findings.Conflicts
		if err := r.ReadJSONFile(runs.ConflictsFile, &cf); err != nil {
			return nil, err
		}
		for _, x := range cf.Conflicts {
			if x.Kind == findings.KindChanged {
				c.ChangedOverTime++
			} else {
				c.Conflicts++
			}
		}
	}
	if r.Exists(runs.MergedFile) {
		var dg model.DomainGraph
		if err := r.ReadJSONFile(runs.MergedFile, &dg); err != nil {
			return nil, err
		}
		for _, o := range dg.Objects {
			if len(o.Regions) > 1 {
				c.SharedEntities++
			}
		}
		combined := true
		c.RegionsCombined = &combined
	}

	evs, err := ledger.Events(r)
	if err != nil {
		return nil, err
	}
	c.DeviationsByStage = map[string]int{}
	hc.Deviations = []Deviation{}
	for _, ev := range evs {
		if ev.Command != "ledger append" || ev.Data["kind"] != "deviation" {
			continue
		}
		st, _ := ev.Data["stage"].(string)
		note, _ := ev.Data["note"].(string)
		hc.Deviations = append(hc.Deviations, Deviation{Seq: ev.Seq, At: ev.At, Stage: st, Note: note})
		c.DeviationsByStage[st]++
	}
	c.Deviations = len(hc.Deviations)

	tomb, err := claims.Retracted(r)
	if err != nil {
		return nil, err
	}
	for _, t := range tomb {
		hc.Retractions = append(hc.Retractions, t)
	}
	sort.Slice(hc.Retractions, func(i, j int) bool { return hc.Retractions[i].ID < hc.Retractions[j].ID })
	c.RetractedClaims = len(hc.Retractions)

	if hc.Content, err = content.Report(r); err != nil {
		return nil, err
	}

	hc.Gates = gates(r, cfg)
	for _, g := range hc.Gates {
		switch g.Status {
		case "passed":
			hc.GatesPassed++
		case "failed":
			hc.GatesFailed++
		default:
			hc.GatesUnchecked++
		}
	}
	hc.Summary = summary(hc)
	hc.Limits = limits(hc)
	return hc, nil
}

// currentSpecHash is run.json's spec_hash only while spec.json still validates and hashes to it (D-097): an
// edited or invalid spec reports no hash rather than a stale one.
func currentSpecHash(r *runs.Run) string {
	if r.Record.SpecHash == "" {
		return ""
	}
	b, err := os.ReadFile(r.Path(runs.SpecFile))
	if err != nil {
		return ""
	}
	if errs, err := schema.Validate("Spec", b); err != nil || len(errs) > 0 {
		return ""
	}
	if h, _, err := schema.SpecHash(b); err != nil || h != r.Record.SpecHash {
		return ""
	}
	return r.Record.SpecHash
}

func gates(r *runs.Run, cfg *config.Config) []Gate {
	implemented := map[string]bool{}
	for _, g := range cfg.Report.Implemented {
		implemented[g] = true
	}
	latest := map[string]model.GateResult{}
	g1 := map[string]model.GateResult{} // per file
	for _, res := range r.Record.GateResults {
		if res.Gate == "G1" {
			for _, f := range res.Files {
				g1[f] = res
			}
			continue
		}
		if prev, ok := latest[res.Gate]; !ok || res.At >= prev.At {
			latest[res.Gate] = res
		}
	}
	var out []Gate
	for _, id := range cfg.Report.Gates {
		g := Gate{Gate: id, Name: gateNames[id]}
		switch {
		case !implemented[id]:
			g.Status, g.Reason = "unchecked", "not part of this build"
		case id == "G1":
			if len(g1) == 0 {
				g.Status, g.Reason = "unchecked", "no format check was recorded for this run"
				break
			}
			files := make([]string, 0, len(g1))
			failed := []string{}
			for f, res := range g1 {
				files = append(files, f)
				if res.Verdict != "pass" {
					failed = append(failed, f)
				}
			}
			sort.Strings(files)
			sort.Strings(failed)
			g.Files = files
			g.Status = "passed"
			g.Summary = fmt.Sprintf("%d file(s) checked, and every claim was checked as it was recorded", len(files))
			if len(failed) > 0 {
				g.Status = "failed"
				g.Summary = fmt.Sprintf("%d of %d file(s) failed: %s", len(failed), len(files), strings.Join(failed, ", "))
			}
		default:
			res, ok := latest[id]
			if !ok {
				g.Status, g.Reason = "unchecked", "this check was not run"
				break
			}
			g.At, g.Summary = res.At, res.Summary
			switch res.Verdict {
			case "pass":
				g.Status = "passed"
			case "fail":
				g.Status = "failed"
			case "incomplete":
				g.Status, g.Reason = "unchecked", "only part of this check could run, because some of the run's files did not exist yet"
			default:
				g.Status, g.Reason = "unchecked", "the check could not run on this run's files"
			}
			if id == "G2" && res.InputsHash != "" && res.InputsHash != r.HashFiles(res.Files) {
				g.Status, g.Reason = "unchecked", "the files changed after this check ran (stale); run it again"
			}
		}
		out = append(out, g)
	}
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

func summary(hc *HowChecked) []string {
	c := hc.Counts
	s := []string{
		fmt.Sprintf("%s from %s, published by %s.", plural(c.Claims, "statement was gathered", "statements were gathered"),
			plural(c.Sources, "source", "sources"), plural(c.IndependentSources, "independent publisher", "independent publishers")),
		fmt.Sprintf("The question was split into %s; %d of them returned evidence.", plural(c.RegionsPlanned, "part", "parts"), c.RegionsGathered),
		fmt.Sprintf("%s verified and %s on a single source.", plural(c.Verified, "point is", "points are"), plural(c.SingleSource, "rests", "rest")),
		hc.Rule,
	}
	if c.Conflicts > 0 {
		s = append(s, fmt.Sprintf("%s where sources disagree; both sides are shown and no winner is picked.", plural(c.Conflicts, "point is contested", "points are contested")))
	}
	if c.ChangedOverTime > 0 {
		s = append(s, fmt.Sprintf("%s over time: sources give different values for different dates, and each value is shown with its date.", plural(c.ChangedOverTime, "point changed", "points changed")))
	}
	if c.Conflicts == 0 && c.ChangedOverTime == 0 && c.Findings > 0 {
		s = append(s, "No sources disagreed on the same point.")
	}
	s = append(s, fmt.Sprintf("Checks: %d passed, %d failed, %d not run.", hc.GatesPassed, hc.GatesFailed, hc.GatesUnchecked))
	if c.RetractedClaims > 0 {
		s = append(s, fmt.Sprintf("%s withdrawn after gathering, each with its reason, and not counted.",
			plural(c.RetractedClaims, "statement was", "statements were")))
	}
	if c.Deviations > 0 {
		s = append(s, fmt.Sprintf("The process departed from its plan in %s, each logged with a reason.", plural(c.Deviations, "place", "places")))
	}
	for _, set := range hc.Content {
		s = append(s, contentSummary(set))
	}
	return s
}

// contentSummary is one sentence per content set: its size and, once detected, its verdict counts (zeros
// left out), in the order a reader weighs them.
func contentSummary(set content.SetReport) string {
	lines := plural(set.Items, "line", "lines")
	if set.State == content.NeverDetected {
		return fmt.Sprintf("Content %q: %s, not yet checked against the findings.", set.Name, lines)
	}
	var parts []string
	for _, v := range []struct{ verdict, words string }{
		{content.Verified, "verified"}, {content.SingleSource, "on a single source"}, {content.Contested, "contested"},
		{content.Unsupported, "unsupported"}, {content.Framing, "framing"},
	} {
		if n := set.Counts[v.verdict]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, v.words))
		}
	}
	return fmt.Sprintf("Content %q: %s checked against the findings: %s.", set.Name, lines, strings.Join(parts, ", "))
}

// contentLimits are what a content set leaves open for the reader: lines no finding backs, lines on
// contested points, and verdicts that are out of date or were never made.
func contentLimits(set content.SetReport) []string {
	if set.State == content.NeverDetected {
		return []string{fmt.Sprintf("Content %q was never checked against the findings.", set.Name)}
	}
	var l []string
	if n := set.Counts[content.Unsupported]; n > 0 {
		l = append(l, fmt.Sprintf("Content %q has %s no finding backs.", set.Name, plural(n, "line that states a fact", "lines that state facts")))
	}
	if n := set.Counts[content.Contested]; n > 0 {
		l = append(l, fmt.Sprintf("Content %q has %s; both sides need to be shown.", set.Name, plural(n, "line on a contested point", "lines on contested points")))
	}
	if set.State == content.Stale {
		l = append(l, fmt.Sprintf("Content %q changed since it was last checked, or its findings or rules did; its line counts may be out of date.", set.Name))
	}
	return l
}

func limits(hc *HowChecked) []string {
	c := hc.Counts
	var l []string
	if len(c.RegionsNotGathered) > 0 {
		l = append(l, "No evidence was gathered for: "+strings.Join(c.RegionsNotGathered, ", ")+".")
	}
	if c.RegionsCombined == nil {
		l = append(l, "The parts of the research were not combined into one picture.")
	} else if c.SharedEntities == 0 && c.RegionsGathered > 1 {
		l = append(l, "The parts were researched separately; no shared subjects were found between them.")
	}
	if c.Findings == 0 {
		l = append(l, "No points were assessed for agreement between sources.")
	} else if c.Verified == 0 {
		l = append(l, "Nothing reached the verified bar; treat every point as provisional.")
	}
	for _, g := range hc.Gates {
		if g.Status == "unchecked" && g.Reason != "not part of this build" {
			l = append(l, fmt.Sprintf("Not checked: %s (%s).", strings.ToLower(g.Name[:1])+g.Name[1:], g.Reason))
		}
	}
	for _, set := range hc.Content {
		l = append(l, contentLimits(set)...)
	}
	l = append(l, "Disagreements are listed, not resolved: weighing them is left to the reader.")
	return l
}
