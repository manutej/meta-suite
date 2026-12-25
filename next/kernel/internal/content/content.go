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
// History (every put and detect) is in the run's ledger, not in files. Put and detect hold the set's lock
// (content/<slug>/meta.json.lock, the kernel's <file>.lock convention) while they write and record, so concurrent calls on one set land whole and in the
// ledger's order. Status and Report only read and take no lock: detect writes the summary last, so a read
// that races a detect can only see a set as stale, never as wrongly fresh.
package content

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"strings"

	"github.com/manutej/meta-suite/next/kernel/internal/fsx"
	"github.com/manutej/meta-suite/next/kernel/internal/kerr"
	"github.com/manutej/meta-suite/next/kernel/internal/lock"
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

// Blocks reports whether a verdict fails the check (the exit-1 verdicts of `meta content detect`).
func Blocks(verdict string) bool { return verdict == Unsupported || verdict == Contested }

// States reported by Status.
const (
	Fresh         = "fresh"
	Stale         = "stale"
	NeverDetected = "never_detected"
)

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// CheckSlug returns a usage error unless name is a valid set slug. The slug is the only part of a set's
// path that comes from the caller, and it cannot hold '/', '.' or '\', so it cannot leave content/.
func CheckSlug(name string) error {
	if !slugRe.MatchString(name) {
		return kerr.New("usage", "--name %q is not a valid slug: 1 to 64 characters of a-z, 0-9 and '-', not starting with '-' (e.g. film-script)", name)
	}
	return nil
}

// setRel is the run-relative path of a file in set name.
func setRel(name, file string) string { return path.Join(Dir, name, file) }

// checkDirs refuses a content/ or content/<slug>/ that exists but is not a plain directory of the run: a
// symbolic link there would make put and detect write (and status and report read) outside the run.
func checkDirs(r *runs.Run, rels ...string) error {
	for _, rel := range rels {
		fi, err := os.Lstat(r.Path(rel))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return kerr.Wrap("io", err)
		}
		if !fi.IsDir() {
			return kerr.New("io", "%s in %s is not a directory (a symbolic link?); `meta content` reads and writes only inside the run: replace it with a directory",
				rel, r.Dir)
		}
	}
	return nil
}

// checkSetDirs is checkDirs for content/ and the directory of set name.
func checkSetDirs(r *runs.Run, name string) error { return checkDirs(r, Dir, path.Join(Dir, name)) }

// withLock runs fn while holding set name's lock (on meta.json, the set's record). Taking it creates the set
// directory, so callers other than Put first check that the set exists.
func withLock(r *runs.Run, name string, fn func() error) error {
	if err := checkSetDirs(r, name); err != nil {
		return err
	}
	return kerr.Wrap("io", lock.With(r.Path(setRel(name, MetaFile)), fn))
}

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
	if errs := checkItems(items); len(errs) > 0 {
		return errs, nil, nil
	}
	return nil, items, nil
}

// checkItems applies the kernel's own ContentSet rules to schema-valid items.
func checkItems(items []Item) []schema.Error {
	var errs []schema.Error
	bad := func(loc, rule, msg string) {
		errs = append(errs, schema.Error{InstanceLocation: loc, KeywordLocation: "kernel/content/" + rule, Message: msg})
	}
	given := map[string]bool{}
	for _, it := range items {
		if it.ID != nil {
			given[*it.ID] = true
		}
	}
	first := map[string]int{}
	for i, it := range items {
		at := fmt.Sprintf("/%d", i)
		if strings.TrimSpace(it.Text) == "" {
			bad(at+"/text", "text_blank", "text is only whitespace; every item needs words")
		}
		switch g := generatedID(i); {
		case it.ID == nil && given[g]:
			// Without this an id-less item and an explicit "c-0003" would share a detection id.
			bad(at, "id_unique", fmt.Sprintf("this item has no id, so it is named %q by its position, but another item already has that id; give it an id", g))
		case it.ID != nil:
			if j, dup := first[*it.ID]; dup {
				bad(at+"/id", "id_unique", fmt.Sprintf("id %q is already used by item %d; ids must be unique", *it.ID, j))
			} else {
				first[*it.ID] = i
			}
		}
		if it.TStart != nil && it.TEnd != nil && *it.TEnd < *it.TStart {
			bad(at+"/t_end", "t_order", fmt.Sprintf("t_end %v is before t_start %v", *it.TEnd, *it.TStart))
		}
	}
	schema.Sort(errs)
	return errs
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

// Put stores doc, unchanged, as set name, replacing an earlier set of that name, then calls record (the
// ledger append) while still holding the set's lock. A doc that breaks a rule is returned as a Rejection;
// nothing is written and record is not called. An error from record is returned unchanged.
func Put(r *runs.Run, name string, doc []byte, record func(*PutResult) error) (*PutResult, *Rejection, error) {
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
	res := &PutResult{Name: name, Items: len(items), ContentSHA256: sum, Path: r.Path(setRel(name, ContentFile))}
	err = withLock(r, name, func() error {
		if err := fsx.WriteAtomic(res.Path, doc); err != nil {
			return kerr.Wrap("io", err)
		}
		m := Meta{Name: name, Items: len(items), ContentSHA256: sum, PutAt: runs.Stamp(runs.Now())}
		if err := fsx.WriteJSON(r.Path(setRel(name, MetaFile)), m); err != nil {
			return kerr.Wrap("io", err)
		}
		return record(res)
	})
	if err != nil {
		return nil, nil, err
	}
	return res, nil, nil
}

// readSetContent reads set name's content.json, with a "store it first" precondition error when the set was
// never put.
func readSetContent(r *runs.Run, name string) ([]byte, error) {
	doc, err := os.ReadFile(r.Path(setRel(name, ContentFile)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, errNoSet(r, name)
	}
	if err != nil {
		return nil, kerr.Wrap("io", err)
	}
	return doc, nil
}

func errNoSet(r *runs.Run, name string) error {
	return kerr.New("precondition", "no content set %q in %s; store it first with `meta content put %s --name %s --file <items.json>`",
		name, r.Dir, r.Dir, name)
}

// StatusResult is printed by `meta content status`.
type StatusResult struct {
	Name    string   `json:"name"`
	State   string   `json:"state"`
	Reasons []string `json:"reasons"`
}

// Status says whether set name's detections still match its content, the run's findings and the rules copy:
// fresh when all three hash as recorded at detect time, stale (with a reason per changed or unreadable
// input) otherwise, and never_detected when the set has no detections.summary.json. It writes nothing.
func Status(r *runs.Run, name string) (*StatusResult, error) {
	if err := CheckSlug(name); err != nil {
		return nil, err
	}
	if err := checkSetDirs(r, name); err != nil {
		return nil, err
	}
	if !r.Exists(setRel(name, ContentFile)) && !r.Exists(setRel(name, MetaFile)) {
		return nil, errNoSet(r, name)
	}
	st, _, err := status(r, name)
	return st, err
}

// status is Status for a set known to exist; it also returns the summary it compared against (nil when
// never detected).
func status(r *runs.Run, name string) (*StatusResult, *Summary, error) {
	res := &StatusResult{Name: name, Reasons: []string{}}
	var s Summary
	if err := fsx.ReadJSON(r.Path(setRel(name, SummaryFile)), &s); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, nil, kerr.New("invalid_json", "%s: %v; run `meta content detect` again", setRel(name, SummaryFile), err)
		}
		res.State = NeverDetected
		res.Reasons = append(res.Reasons, "no detections yet: run `meta content detect "+r.Dir+" --name "+name+" --rules <rules.json>`")
		return res, nil, nil
	}
	for _, in := range []struct{ rel, label, want string }{
		{setRel(name, ContentFile), "content", s.ContentSHA256},
		{runs.FindingsFile, "findings", s.FindingsSHA256},
		{setRel(name, RulesFile), "rules", s.RulesSHA256},
	} {
		b, err := os.ReadFile(r.Path(in.rel))
		switch {
		case err != nil:
			res.Reasons = append(res.Reasons, fmt.Sprintf("%s (%s) cannot be read since detect: %v", in.label, in.rel, err))
		case fsx.SHA256(b) != in.want:
			res.Reasons = append(res.Reasons, fmt.Sprintf("%s (%s) changed since detect at %s", in.label, in.rel, s.DetectedAt))
		}
	}
	res.State = Fresh
	if len(res.Reasons) > 0 {
		res.State = Stale
	}
	return res, &s, nil
}

// SetReport is one content set's line in how_checked.json.
type SetReport struct {
	Name   string         `json:"name"`
	Items  int            `json:"items"`
	Counts map[string]int `json:"counts"`
	State  string         `json:"state"`
}

// Report lists every content set of the run, sorted by name, with its item count (as recorded at put), the
// counts of its last detect ({} when never detected) and its state. A directory under content/ that is not
// a set (no meta.json, or a name that is not a slug) is skipped.
func Report(r *runs.Run) ([]SetReport, error) {
	out := []SetReport{}
	if err := checkDirs(r, Dir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(r.Path(Dir))
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, kerr.Wrap("io", err)
	}
	for _, e := range entries { // os.ReadDir sorts by name; a symbolic link is not IsDir, so it is skipped
		name := e.Name()
		if !e.IsDir() || CheckSlug(name) != nil || !r.Exists(setRel(name, MetaFile)) {
			continue
		}
		var m Meta
		if err := r.ReadJSONFile(setRel(name, MetaFile), &m); err != nil {
			return nil, err
		}
		st, s, err := status(r, name)
		if err != nil {
			return nil, err
		}
		sr := SetReport{Name: name, Items: m.Items, Counts: map[string]int{}, State: st.State}
		if s != nil {
			for k, v := range s.Counts {
				sr.Counts[k] = v
			}
		}
		out = append(out, sr)
	}
	return out, nil
}
