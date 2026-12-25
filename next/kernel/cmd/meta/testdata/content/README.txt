SYNTHETIC fixtures for `meta content` (content_test.go). Hand-written; the run they are detected against is
the synthetic e2e scenario (../synthetic/e2e: Org Alpha, City One, *.example publishers), built for real
through claim add -> claims merge -> findings verify, so the finding ids are the kernel's own.
  items.json          12 items, one or more per verdict and per precedence rule (see the "why" in content_test.go).
                      Items 2 and 4 (index 1 and 3) carry no id: the kernel names them c-0002 and c-0004 by position.
  items-clean.json    3 items with no unsupported and no contested verdict: detect exits 0.
  items-v2.json       a second version of a set, for the re-put test.
  rules.tmpl.json     rules keyed by finding; {{name}} is replaced at test time by that finding's id.
  rules-unknown.tmpl.json  one real finding plus two ids that are in no findings.jsonl.
  rules-badregex.tmpl.json one real finding with a pattern that is not valid RE2.
  framing.json        framing patterns; framing-bad.json has an invalid one.
  bad/*.json          one ContentSet rule broken per file (name says which).
