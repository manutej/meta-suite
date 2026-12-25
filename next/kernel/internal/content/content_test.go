package content

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/manutej/meta-suite/next/kernel/internal/kerr"
	"github.com/manutej/meta-suite/next/kernel/internal/model"
)

// Unit tests for the pure parts of `meta content`. The CLI behaviour (files, ledger, exit codes) is pinned
// in cmd/meta/content_test.go and content_extra_test.go.

func kind(err error) string {
	var ke *kerr.Error
	if errors.As(err, &ke) {
		return ke.Kind
	}
	return ""
}

func TestCheckSlug(t *testing.T) {
	for _, ok := range []string{"a", "9", "film-script", "a" + strings.Repeat("-", 63)} {
		if err := CheckSlug(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-a", "A", "a_b", "a.b", "..", "a/b", `a\b`, "é", "a" + strings.Repeat("b", 64)} {
		if k := kind(CheckSlug(bad)); k != "usage" {
			t.Errorf("%q: kind %q, want usage", bad, k)
		}
	}
}

func TestCheck(t *testing.T) {
	cases := []struct {
		doc  string
		locs []string // instance locations of the errors, sorted; nil = valid
	}{
		{`[{"text":"a"}]`, nil},
		{`[{"id":"x","section":"s","t_start":1,"t_end":1,"text":"a"}]`, nil}, // t_end == t_start is fine
		{"[\r\n {\"text\": \"Grüße, 世界\"}\r\n]\r\n", nil},                    // CRLF and unicode
		{`[{"text":" \t\n "}]`, []string{"/0/text"}},
		{`[{"text":"a"},{"text":"\u00a0"}]`, []string{"/1/text"}}, // non-breaking space is whitespace
		{`[{"id":"x","text":"a"},{"id":"x","text":"b"},{"id":"x","text":"c"}]`, []string{"/1/id", "/2/id"}},
		{`[{"text":"a"},{"text":"b","id":"c-0001"}]`, []string{"/0"}}, // generated c-0001 collides
		{`[{"text":"a","id":"c-0001"}]`, nil},                         // an item may carry its own positional name
		{`[{"t_start":2,"t_end":1,"text":"a"}]`, []string{"/0/t_end"}},
		{`[{"text":" ","t_start":2,"t_end":1}]`, []string{"/0/t_end", "/0/text"}},
	}
	for _, c := range cases {
		errs, items, err := Check([]byte(c.doc))
		if err != nil {
			t.Fatalf("%s: %v", c.doc, err)
		}
		var locs []string
		for _, e := range errs {
			locs = append(locs, e.InstanceLocation)
			if !strings.HasPrefix(e.KeywordLocation, "kernel/content/") || e.Message == "" {
				t.Errorf("%s: error %+v", c.doc, e)
			}
		}
		if !reflect.DeepEqual(locs, c.locs) {
			t.Errorf("%s: errors at %v, want %v", c.doc, locs, c.locs)
		}
		if (c.locs == nil) != (items != nil) {
			t.Errorf("%s: items %v with errors %v", c.doc, items, locs)
		}
	}
	// Schema-level failures come back as errors, not as a Go error: the caller prints them as a verdict.
	for _, doc := range []string{"", "[]", "{}", "[{", "\ufeff[{\"text\":\"a\"}]", `[{"text":"a","extra":1}]`, `[{"id":1,"text":"a"}]`} {
		errs, items, err := Check([]byte(doc))
		if err != nil || len(errs) == 0 || items != nil {
			t.Errorf("%q: errs %v items %v err %v", doc, errs, items, err)
		}
	}
}

func TestItemID(t *testing.T) {
	id := "open"
	if got := ItemID(Item{ID: &id}, 5); got != "open" {
		t.Errorf("own id: %q", got)
	}
	if got := ItemID(Item{}, 0); got != "c-0001" {
		t.Errorf("generated: %q", got)
	}
	if got := ItemID(Item{}, 9999); got != "c-10000" {
		t.Errorf("past 9999: %q", got)
	}
}

func TestVerdictPrecedence(t *testing.T) {
	ix := findingIndex{
		byID: map[string]model.Finding{
			"V":  {ID: "V", Kind: "verified", Confidence: "settled"},
			"S":  {ID: "S", Kind: "single_source", Confidence: "single_source"},
			"VC": {ID: "VC", Kind: "verified", Confidence: "contested"},
			"SD": {ID: "SD", Kind: "single_source", Confidence: "single_source"}, // contested only via conflicts.json
		},
		contested: map[string]bool{"SD": true},
	}
	cases := []struct {
		ids                 []string
		framing, factMarker bool
		want                string
	}{
		{[]string{"V"}, false, false, Verified},
		{[]string{"S"}, false, false, SingleSource},
		{[]string{"S", "V"}, false, false, Verified},
		{[]string{"V", "S"}, false, false, Verified}, // order does not matter
		{[]string{"VC"}, false, false, Contested},
		{[]string{"SD"}, false, false, Contested},
		{[]string{"SD", "V"}, false, false, Contested},
		{[]string{"V", "VC"}, false, false, Contested}, // contested beats an earlier verified
		{[]string{"V"}, true, true, Verified},          // a matched finding beats framing and fact markers
		{nil, true, true, Framing},                     // framing beats a fact marker
		{nil, false, true, Unsupported},
		{nil, false, false, Framing},
		{[]string{}, false, true, Unsupported},
	}
	for _, c := range cases {
		if got := verdict(c.ids, ix, c.framing, c.factMarker); got != c.want {
			t.Errorf("verdict(%v, framing=%v, marker=%v) = %s, want %s", c.ids, c.framing, c.factMarker, got, c.want)
		}
	}
	for _, v := range Verdicts {
		if Blocks(v) != (v == Unsupported || v == Contested) {
			t.Errorf("Blocks(%s) = %v", v, Blocks(v))
		}
	}
}

func TestCompileRules(t *testing.T) {
	ix := findingIndex{byID: map[string]model.Finding{"F-a": {ID: "F-a"}, "F-b": {ID: "F-b"}}}
	_, err := compileRules([]byte(`{"F-b":["two"],"F-a":["one","uno"],"F-x":null}`), ix)
	if kind(err) != "rules_unknown_finding" || !strings.Contains(err.Error(), "F-x") || strings.Contains(err.Error(), "F-a,") {
		t.Fatalf("unknown id: %v", err)
	}
	rules, err := compileRules([]byte(`{"F-b":["two"],"F-a":["one","UNO"],"F-c":[]}`), findingIndex{byID: map[string]model.Finding{
		"F-a": {}, "F-b": {}, "F-c": {}}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rules {
		got = append(got, r.findingID+":"+r.re.String())
	}
	if want := []string{"F-a:(?i)one", "F-a:(?i)UNO", "F-b:(?i)two"}; !reflect.DeepEqual(got, want) {
		t.Errorf("rules in finding-id order: %v, want %v", got, want)
	}
	if !rules[1].re.MatchString("Uno momento") {
		t.Error("rules match case-insensitively")
	}
	for doc, want := range map[string]string{
		`[]`:                    "invalid_json",
		`null`:                  "invalid_json",
		`{"F-a":"one"}`:         "invalid_json",
		`{"F-a":[""]}`:          "usage",
		`{"F-a":["(unclosed"]}`: "usage",
		`{"F-a":["a{1001}"]}`:   "usage", // RE2 bounds repetition; a catastrophic pattern cannot be written
	} {
		if _, err := compileRules([]byte(doc), ix); kind(err) != want {
			t.Errorf("%s: %v, want kind %s", doc, err, want)
		}
	}
}

func TestCompileFraming(t *testing.T) {
	if res, err := compileFraming(nil); err != nil || res != nil {
		t.Errorf("no --framing: %v %v", res, err)
	}
	res, err := compileFraming([]byte(`{"patterns":["^imagine\\b"]}`))
	if err != nil || len(res) != 1 || !res[0].MatchString("IMAGINE a world") {
		t.Errorf("framing: %v %v", res, err)
	}
	for doc, want := range map[string]string{
		`{}`:                  "invalid_json",
		`{"patterns":null}`:   "invalid_json",
		`[]`:                  "invalid_json",
		`{"patterns":[""]}`:   "usage",
		`{"patterns":["(?"]}`: "usage",
	} {
		if _, err := compileFraming([]byte(doc)); kind(err) != want {
			t.Errorf("%s: %v, want kind %s", doc, err, want)
		}
	}
	if res, err := compileFraming([]byte(`{"patterns":[]}`)); err != nil || len(res) != 0 {
		t.Errorf("empty pattern list is allowed: %v %v", res, err)
	}
}

func TestSortedKeysNeverNil(t *testing.T) {
	if got := sortedKeys(nil); got == nil || len(got) != 0 {
		t.Errorf("sortedKeys(nil) = %#v", got)
	}
	if got := sortedKeys(map[string]bool{"b": true, "a": true}); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("sorted: %v", got)
	}
}
