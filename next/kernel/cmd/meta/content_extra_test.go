package main

// Tests added in the refactor phase of `meta content` for behaviour the red tests (content_test.go, locked)
// leave open: the run directory is the only place the command writes, status is read-only, concurrent puts
// and detects leave a set (and its ledger history) consistent, detect reports the findings' own
// independence keys, and how_checked.json says in words what the content sets show.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// A set directory (or the content directory) that is a symbolic link would let put and detect write outside
// the run. The kernel refuses it and writes nothing through the link.
func TestContentRefusesSymlinkedDirs(t *testing.T) {
	dir, ids := contentRun(t)
	in := contentFile(t, "items-clean.json")
	outside := t.TempDir()

	if err := os.MkdirAll(filepath.Join(dir, "content"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, contentDir(dir, "evil")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if k := meta(t, "", "content put", dir, "--name", "evil", "--file", in).errKind(t); k != "io" {
		t.Errorf("put through a symlinked set dir: kind %q, want io", k)
	}
	rules := rulesFile(t, "rules.tmpl.json", ids)
	if k := meta(t, "", "content detect", dir, "--name", "evil", "--rules", rules).errKind(t); k != "io" {
		t.Errorf("detect through a symlinked set dir: kind %q, want io", k)
	}
	if k := meta(t, "", "content status", dir, "--name", "evil").errKind(t); k != "io" {
		t.Errorf("status through a symlinked set dir: kind %q, want io", k)
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Fatalf("wrote outside the run: %v", ents)
	}

	// The same for the content directory itself.
	dir2, _ := contentRun(t)
	outside2 := t.TempDir()
	if err := os.Symlink(outside2, filepath.Join(dir2, "content")); err != nil {
		t.Fatal(err)
	}
	if k := meta(t, "", "content put", dir2, "--name", "film", "--file", in).errKind(t); k != "io" {
		t.Errorf("put through a symlinked content dir: kind %q, want io", k)
	}
	if ents, _ := os.ReadDir(outside2); len(ents) != 0 {
		t.Fatalf("wrote outside the run: %v", ents)
	}
	// A report on such a run fails loudly rather than reading another tree as the run's content.
	if k := meta(t, "", "report", dir2).errKind(t); k != "io" {
		t.Errorf("report with a symlinked content dir: kind %q, want io", k)
	}
}

// status answers a question: it changes nothing in the run, not even the ledger, so it also works on a run
// that is read-only (an archived or CI artefact).
func TestContentStatusIsReadOnly(t *testing.T) {
	dir, ids := contentRun(t)
	must(t, "", "content put", dir, "--name", "film", "--file", contentFile(t, "items-clean.json"))
	ledger := filepath.Join(dir, "ledger.jsonl")

	before := readBytes(t, ledger)
	if r := meta(t, "", "content status", dir, "--name", "film"); r.code != 1 {
		t.Fatalf("never_detected: exit %d", r.code)
	}
	if after := readBytes(t, ledger); !bytes.Equal(before, after) {
		t.Fatalf("status (never_detected) appended to the ledger:\n%s", after[len(before):])
	}
	meta(t, "", "content detect", dir, "--name", "film", "--rules", rulesFile(t, "rules.tmpl.json", ids))
	before = readBytes(t, ledger)
	must(t, "", "content status", dir, "--name", "film")
	meta(t, "", "content status", dir, "--name", "nope") // an error is not logged either
	if after := readBytes(t, ledger); !bytes.Equal(before, after) {
		t.Fatalf("status appended to the ledger:\n%s", after[len(before):])
	}
}

// Concurrent puts of the same slug each land whole: content.json and meta.json describe the same bytes, and
// the last "content put" event in the ledger is the set that is on disk.
func TestContentConcurrentPutsStayConsistent(t *testing.T) {
	dir, _ := contentRun(t)
	files := []string{contentFile(t, "items.json"), contentFile(t, "items-v2.json"), contentFile(t, "items-clean.json")}
	const n = 24
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = meta(t, "", "content put", dir, "--name", "film", "--file", files[i%len(files)]).code
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != 0 {
			t.Fatalf("put %d: exit %d", i, c)
		}
	}
	stored := sha256hex(readBytes(t, filepath.Join(contentDir(dir, "film"), "content.json")))
	var m map[string]any
	readJSON(t, filepath.Join(contentDir(dir, "film"), "meta.json"), &m)
	if m["content_sha256"] != stored {
		t.Fatalf("meta.json says %v, content.json hashes %s", m["content_sha256"], stored)
	}
	puts := eventsFor(ledgerEvents(t, dir), "content put")
	if len(puts) != n {
		t.Fatalf("want %d content put events, got %d", n, len(puts))
	}
	if last := puts[len(puts)-1]["data"].(map[string]any)["content_sha256"]; last != stored {
		t.Fatalf("last content put event is %v, the set on disk is %s", last, stored)
	}
}

// Concurrent detects with different rules leave one detect's files, never a mix: the rules copy, the
// detections and the summary agree, and the last "content detect" event is that summary.
func TestContentConcurrentDetectsStayConsistent(t *testing.T) {
	dir, ids := contentRun(t)
	must(t, "", "content put", dir, "--name", "film", "--file", contentFile(t, "items.json"))
	full := rulesFile(t, "rules.tmpl.json", ids)
	none := filepath.Join(t.TempDir(), "none.json")
	if err := os.WriteFile(none, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Each rules file gives its own detections; record them one at a time first.
	want := map[string][]byte{}
	for _, p := range []string{full, none} {
		meta(t, "", "content detect", dir, "--name", "film", "--rules", p)
		want[sha256hex(readBytes(t, p))] = readBytes(t, filepath.Join(contentDir(dir, "film"), "detections.jsonl"))
	}
	if bytes.Equal(want[sha256hex(readBytes(t, full))], want[sha256hex(readBytes(t, none))]) {
		t.Fatal("fixture: both rules files give the same detections")
	}

	const n = 24
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := full
			if i%2 == 1 {
				p = none
			}
			if c := meta(t, "", "content detect", dir, "--name", "film", "--rules", p).code; c == 2 {
				t.Errorf("detect %d could not run", i)
			}
		}(i)
	}
	wg.Wait()

	set := contentDir(dir, "film")
	rulesSum := sha256hex(readBytes(t, filepath.Join(set, "rules.json")))
	var sum map[string]any
	readJSON(t, filepath.Join(set, "detections.summary.json"), &sum)
	if sum["rules_sha256"] != rulesSum {
		t.Fatalf("summary rules_sha256 %v, rules.json hashes %s", sum["rules_sha256"], rulesSum)
	}
	if got := readBytes(t, filepath.Join(set, "detections.jsonl")); !bytes.Equal(got, want[rulesSum]) {
		t.Fatalf("detections.jsonl is not the one rules.json gives")
	}
	dets := eventsFor(ledgerEvents(t, dir), "content detect")
	if last := dets[len(dets)-1]["data"].(map[string]any)["rules_sha256"]; last != rulesSum {
		t.Fatalf("last content detect event is for rules %v, the set on disk for %s", last, rulesSum)
	}
}

// independent_publishers are the matched findings' own independence_keys, exactly as `findings verify`
// wrote them: detect does not normalise them a second time (doing so is not idempotent: "www.www.x"
// loses a second "www." and can merge two publishers the findings count apart).
func TestContentDetectKeepsFindingsIndependenceKeys(t *testing.T) {
	dir, ids := contentRun(t)
	fpath := filepath.Join(dir, "findings.jsonl")
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(readBytes(t, fpath))), "\n") {
		var f map[string]any
		if err := json.Unmarshal([]byte(l), &f); err != nil {
			t.Fatal(err)
		}
		if f["id"] == ids["has_part_delta"] {
			f["independence_keys"] = []string{"www.www.example.org"}
		}
		b, _ := json.Marshal(f)
		out = append(out, string(b))
	}
	if err := os.WriteFile(fpath, []byte(strings.Join(out, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	items := filepath.Join(t.TempDir(), "items.json")
	if err := os.WriteFile(items, []byte(`[{"id":"delta","text":"Org Alpha includes Unit Delta."}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	must(t, "", "content put", dir, "--name", "film", "--file", items)
	must(t, "", "content detect", dir, "--name", "film", "--rules", rulesFile(t, "rules.tmpl.json", ids))
	d := readDetections(t, filepath.Join(contentDir(dir, "film"), "detections.jsonl"))
	if len(d) != 1 || fmt.Sprint(d[0].IndependentPublishers) != "[www.www.example.org]" {
		t.Fatalf("independent_publishers %+v, want the finding's key unchanged", d)
	}
}

// how_checked.json says in words what the content sets show: a summary line per set, and a limit for a
// set with lines no finding backs, with contested lines, that is stale or that was never checked.
func TestContentInReportSentences(t *testing.T) {
	dir, ids := contentRun(t)
	must(t, "", "content put", dir, "--name", "film", "--file", contentFile(t, "items.json"))
	must(t, "", "content put", dir, "--name", "page", "--file", contentFile(t, "items-clean.json"))
	meta(t, "", "content detect", dir, "--name", "film", "--rules", rulesFile(t, "rules.tmpl.json", ids), "--framing", contentFile(t, "framing.json"))

	read := func() (summary, limits string) {
		t.Helper()
		must(t, "", "report", dir)
		var hc struct {
			Summary []string `json:"summary"`
			Limits  []string `json:"limits"`
		}
		readJSON(t, filepath.Join(dir, "how_checked.json"), &hc)
		return strings.Join(hc.Summary, "\n"), strings.Join(hc.Limits, "\n")
	}
	s, l := read()
	for _, want := range []string{
		`Content "film": 12 lines checked against the findings: 3 verified, 1 on a single source, 3 contested, 3 unsupported, 2 framing.`,
		`Content "page": 3 lines, not yet checked against the findings.`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("summary lacks %q:\n%s", want, s)
		}
	}
	for _, want := range []string{
		`Content "film" has 3 lines that state facts no finding backs.`,
		`Content "film" has 3 lines on contested points; both sides need to be shown.`,
		`Content "page" was never checked against the findings.`,
	} {
		if !strings.Contains(l, want) {
			t.Errorf("limits lack %q:\n%s", want, l)
		}
	}
	if strings.Contains(l, "out of date") {
		t.Errorf("a fresh set is reported out of date:\n%s", l)
	}

	cpath := filepath.Join(contentDir(dir, "film"), "content.json")
	if err := os.WriteFile(cpath, bytes.Replace(readBytes(t, cpath), []byte("about trust"), []byte("about hope"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, l := read(); !strings.Contains(l, `Content "film" changed since it was last checked, or its findings or rules did; its line counts may be out of date.`) {
		t.Errorf("stale set not in limits:\n%s", l)
	}

	// A run without content sets says nothing about content.
	dir2, _ := contentRun(t)
	must(t, "", "report", dir2)
	if b := readBytes(t, filepath.Join(dir2, "how_checked.json")); bytes.Contains(b, []byte(`Content \"`)) {
		t.Errorf("a run without content mentions content:\n%s", b)
	}
}

// A fact marker is any decimal digit, not only ASCII: RE2's \d is [0-9], so full-width or Arabic-Indic
// digits would let a dated claim pass as framing (fail open).
func TestContentFactMarkersCatchNonASCIIDigits(t *testing.T) {
	dir, _ := contentRun(t)
	items := filepath.Join(t.TempDir(), "items.json")
	doc := `[{"id":"cjk","text":"創業は２０２６年。"},{"id":"ar","text":"تأسست في ٢٠٢٦"},{"id":"mood","text":"A story about trust."}]`
	if err := os.WriteFile(items, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	none := filepath.Join(t.TempDir(), "none.json")
	if err := os.WriteFile(none, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	must(t, "", "content put", dir, "--name", "intl", "--file", items)
	meta(t, "", "content detect", dir, "--name", "intl", "--rules", none)
	got := map[string]string{}
	for _, d := range readDetections(t, filepath.Join(contentDir(dir, "intl"), "detections.jsonl")) {
		got[d.ID] = d.Verdict
	}
	if want := map[string]string{"cjk": "unsupported", "ar": "unsupported", "mood": "framing"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("verdicts %v, want %v", got, want)
	}
}
