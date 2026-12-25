package main

import (
	"os"

	"github.com/manutej/meta-suite/next/kernel/internal/content"
	"github.com/manutej/meta-suite/next/kernel/internal/fsx"
	"github.com/manutej/meta-suite/next/kernel/internal/kerr"
)

// cmdContentPut stores a content set (ContentSet) in the run, replacing an earlier set of the same name.
// Exit 1 with {valid:false, errors[]} when the items break a rule; the attempt is logged either way.
func cmdContentPut(e *env, args []string) int {
	f, err := parseFlags(args, []string{"name", "file"}, nil)
	if err != nil || len(f.pos) != 1 || !f.set["name"] || f.vals["file"] == "" {
		return e.fail(usageErr("content put"))
	}
	name := f.vals["name"]
	if err := content.CheckSlug(name); err != nil {
		return e.fail(err)
	}
	r, err := openRun(f.pos[0])
	if err != nil {
		return e.fail(err)
	}
	doc, err := os.ReadFile(f.vals["file"])
	if err != nil {
		return e.failRun(r, "content put", kerr.New("io", "--file: %v", err))
	}
	res, rej, err := content.Put(r, name, doc)
	if err != nil {
		return e.failRun(r, "content put", err)
	}
	if rej != nil {
		if err := e.log(r, "content put", false, map[string]any{"name": name, "rejected": true, "errors": rej.Errors,
			"input_sha256": fsx.SHA256(doc)}); err != nil {
			return e.fail(err)
		}
		return e.out(rej, kerr.ExitVerdict)
	}
	if err := e.log(r, "content put", true, map[string]any{"name": res.Name, "items": res.Items, "content_sha256": res.ContentSHA256,
		"path": r.Rel(res.Path)}); err != nil {
		return e.fail(err)
	}
	return e.out(res, 0)
}

// cmdContentDetect gives each item a verdict against findings.jsonl. Exit 1 when any item is unsupported or
// contested (the same verdict code a failing gate uses).
func cmdContentDetect(e *env, args []string) int {
	f, err := parseFlags(args, []string{"name", "rules", "framing"}, nil)
	if err != nil || len(f.pos) != 1 || !f.set["name"] || f.vals["rules"] == "" || (f.set["framing"] && f.vals["framing"] == "") {
		return e.fail(usageErr("content detect"))
	}
	name := f.vals["name"]
	if err := content.CheckSlug(name); err != nil {
		return e.fail(err)
	}
	r, err := openRun(f.pos[0])
	if err != nil {
		return e.fail(err)
	}
	rules, err := os.ReadFile(f.vals["rules"])
	if err != nil {
		return e.failRun(r, "content detect", kerr.New("io", "--rules: %v", err))
	}
	var framing []byte
	if p := f.vals["framing"]; p != "" {
		if framing, err = os.ReadFile(p); err != nil {
			return e.failRun(r, "content detect", kerr.New("io", "--framing: %v", err))
		}
	}
	p := content.Params{FactMarkers: e.cfg.Content.FactMarkers, StripPrefixes: e.cfg.Independence.StripPrefixes}
	res, err := content.Detect(r, p, name, rules, framing)
	if err != nil {
		return e.failRun(r, "content detect", err)
	}
	s := res.Summary
	if err := e.log(r, "content detect", len(res.Blocking) == 0, map[string]any{"kind": "content_detect", "name": s.Name,
		"content_sha256": s.ContentSHA256, "findings_sha256": s.FindingsSHA256, "rules_sha256": s.RulesSHA256, "counts": s.Counts,
		"detected_at": s.DetectedAt, "blocking": len(res.Blocking)}); err != nil {
		return e.fail(err)
	}
	if len(res.Blocking) > 0 {
		return e.out(res, kerr.ExitVerdict)
	}
	return e.out(res, 0)
}

// cmdContentStatus reports whether a set's detections are fresh. Exit 0 only when fresh.
func cmdContentStatus(e *env, args []string) int {
	f, err := parseFlags(args, []string{"name"}, nil)
	if err != nil || len(f.pos) != 1 || !f.set["name"] {
		return e.fail(usageErr("content status"))
	}
	name := f.vals["name"]
	if err := content.CheckSlug(name); err != nil {
		return e.fail(err)
	}
	r, err := openRun(f.pos[0])
	if err != nil {
		return e.fail(err)
	}
	st, err := content.Status(r, name)
	if err != nil {
		return e.failRun(r, "content status", err)
	}
	if err := e.log(r, "content status", st.State == content.Fresh, map[string]any{"name": st.Name, "state": st.State,
		"reasons": st.Reasons}); err != nil {
		return e.fail(err)
	}
	if st.State != content.Fresh {
		return e.out(st, kerr.ExitVerdict)
	}
	return e.out(st, 0)
}
