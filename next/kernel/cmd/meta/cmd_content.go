package main

import (
	"os"

	"github.com/manutej/meta-suite/next/kernel/internal/content"
	"github.com/manutej/meta-suite/next/kernel/internal/fsx"
	"github.com/manutej/meta-suite/next/kernel/internal/kerr"
	runs "github.com/manutej/meta-suite/next/kernel/internal/rundir"
)

// contentArgs parses `meta content <sub> <run_dir> --name <slug> ...`. --name must be given; every flag in
// required must have a non-empty value, and every flag in optional a non-empty value when given. The slug
// is checked before the run is opened, so a bad --name is a usage error wherever the run is.
func contentArgs(sub string, args, required, optional []string) (*flags, *runs.Run, error) {
	f, err := parseFlags(args, append(append([]string{"name"}, required...), optional...), nil)
	ok := err == nil && len(f.pos) == 1 && f.set["name"]
	for _, k := range required {
		ok = ok && f.vals[k] != ""
	}
	for _, k := range optional {
		ok = ok && (!f.set[k] || f.vals[k] != "")
	}
	if !ok {
		return nil, nil, usageErr("content " + sub)
	}
	if err := content.CheckSlug(f.vals["name"]); err != nil {
		return nil, nil, err
	}
	r, err := openRun(f.pos[0])
	if err != nil {
		return nil, nil, err
	}
	return f, r, nil
}

// readFlagFile reads the file named by --flag, as an io error naming the flag.
func readFlagFile(flag, p string) ([]byte, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, kerr.New("io", "--%s: %v", flag, err)
	}
	return b, nil
}

// cmdContentPut stores a content set (ContentSet) in the run, replacing an earlier set of the same name.
// Exit 1 with {valid:false, errors[]} when the items break a rule; the attempt is logged either way.
func cmdContentPut(e *env, args []string) int {
	f, r, err := contentArgs("put", args, []string{"file"}, nil)
	if err != nil {
		return e.fail(err)
	}
	name := f.vals["name"]
	doc, err := readFlagFile("file", f.vals["file"])
	if err != nil {
		return e.failRun(r, "content put", err)
	}
	var logErr error
	res, rej, err := content.Put(r, name, doc, func(res *content.PutResult) error {
		logErr = e.log(r, "content put", true, map[string]any{"name": res.Name, "items": res.Items, "content_sha256": res.ContentSHA256,
			"path": r.Rel(res.Path)})
		return logErr
	})
	switch {
	case logErr != nil:
		return e.fail(logErr)
	case err != nil:
		return e.failRun(r, "content put", err)
	case rej != nil:
		if err := e.log(r, "content put", false, map[string]any{"name": name, "rejected": true, "errors": rej.Errors,
			"input_sha256": fsx.SHA256(doc)}); err != nil {
			return e.fail(err)
		}
		return e.out(rej, kerr.ExitVerdict)
	}
	return e.out(res, kerr.ExitOK)
}

// cmdContentDetect gives each item a verdict against findings.jsonl. Exit 1 when any item is unsupported or
// contested (the same verdict code a failing gate uses).
func cmdContentDetect(e *env, args []string) int {
	f, r, err := contentArgs("detect", args, []string{"rules"}, []string{"framing"})
	if err != nil {
		return e.fail(err)
	}
	rules, err := readFlagFile("rules", f.vals["rules"])
	if err != nil {
		return e.failRun(r, "content detect", err)
	}
	var framing []byte
	if f.set["framing"] {
		if framing, err = readFlagFile("framing", f.vals["framing"]); err != nil {
			return e.failRun(r, "content detect", err)
		}
	}
	p := content.Params{FactMarkers: e.cfg.Content.FactMarkers}
	var logErr error
	res, err := content.Detect(r, p, f.vals["name"], rules, framing, func(res *content.DetectResult) error {
		s := res.Summary
		logErr = e.log(r, "content detect", len(res.Blocking) == 0, map[string]any{"kind": "content_detect", "name": s.Name,
			"content_sha256": s.ContentSHA256, "findings_sha256": s.FindingsSHA256, "rules_sha256": s.RulesSHA256, "counts": s.Counts,
			"detected_at": s.DetectedAt, "blocking": len(res.Blocking)})
		return logErr
	})
	switch {
	case logErr != nil:
		return e.fail(logErr)
	case err != nil:
		return e.failRun(r, "content detect", err)
	case len(res.Blocking) > 0:
		return e.out(res, kerr.ExitVerdict)
	}
	return e.out(res, kerr.ExitOK)
}

// cmdContentStatus reports whether a set's detections are fresh. Exit 0 only when fresh. It only reads:
// nothing is logged, so it also answers on a read-only run.
func cmdContentStatus(e *env, args []string) int {
	f, r, err := contentArgs("status", args, nil, nil)
	if err != nil {
		return e.fail(err)
	}
	st, err := content.Status(r, f.vals["name"])
	if err != nil {
		return e.fail(err)
	}
	if st.State != content.Fresh {
		return e.out(st, kerr.ExitVerdict)
	}
	return e.out(st, kerr.ExitOK)
}
