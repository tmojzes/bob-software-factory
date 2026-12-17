package decide

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseNext(t *testing.T) {
	red := []string{"task test", "task lint"}
	fenced := "Here is my decision.\n```json\n" +
		`{"failures":{"task test":2,"task lint":1},"pieces":[{"instruction":"fix a","area":"a/"}]}` + "\n```\nDone."
	cases := []struct {
		name    string
		final   string
		max     int
		wantErr string
		check   func(t *testing.T, n Next)
	}{
		{"pieces with steps", `{"failures":{"task test":3,"task lint":1},"pieces":[{"instruction":"fix a","area":"a/"},{"instruction":"fix b"}],"steps":["one","two"]}`, 4, "",
			func(t *testing.T, n Next) {
				if len(n.Pieces) != 2 || n.Pieces[0].Area != "a/" || n.Failures["task test"] != 3 || len(n.Steps) != 2 {
					t.Errorf("got %+v", n)
				}
			}},
		{"stuck", `{"failures":{"task test":1,"task lint":2},"stuck":"the base is broken"}`, 4, "",
			func(t *testing.T, n Next) {
				if n.Stuck != "the base is broken" || len(n.Pieces) != 0 {
					t.Errorf("got %+v", n)
				}
			}},
		{"replan", `{"failures":{"task test":1,"task lint":1},"replan":{"reason":"scope grew","plan":"# Plan\n"}}`, 4, "",
			func(t *testing.T, n Next) {
				if n.Replan == nil || n.Replan.Reason != "scope grew" {
					t.Errorf("got %+v", n)
				}
			}},
		{"done", `{"failures":{"task test":1,"task lint":1},"done":"all criteria are met"}`, 4, "",
			func(t *testing.T, n Next) {
				if n.Done != "all criteria are met" || len(n.Pieces) != 0 || n.Stuck != "" || n.Replan != nil {
					t.Errorf("got %+v", n)
				}
			}},
		{"done and pieces", `{"failures":{"task test":1,"task lint":1},"pieces":[{"instruction":"x"}],"done":"why"}`, 4, "exactly one of pieces, stuck, replan or done", nil},
		{"done and stuck", `{"failures":{"task test":1,"task lint":1},"stuck":"why","done":"why"}`, 4, "exactly one of pieces, stuck, replan or done", nil},
		{"blank done alone", `{"failures":{"task test":1,"task lint":1},"done":"  "}`, 4, "exactly one of pieces, stuck, replan or done", nil},
		{"a left out gate on done", `{"failures":{"task test":1},"done":"why"}`, 4, `failures["task lint"]: missing`, nil},
		{"steps with done", `{"failures":{"task test":1,"task lint":1},"done":"why","steps":["a"]}`, 4, "steps: only with pieces", nil},
		{"prose around a fenced object", fenced, 4, "",
			func(t *testing.T, n Next) {
				if len(n.Pieces) != 1 || n.Failures["task test"] != 2 {
					t.Errorf("got %+v", n)
				}
			}},
		{"pieces and stuck", `{"pieces":[{"instruction":"x"}],"stuck":"why"}`, 4, "exactly one of pieces, stuck, replan or done", nil},
		{"pieces and replan", `{"pieces":[{"instruction":"x"}],"replan":{"reason":"r","plan":"p"}}`, 4, "exactly one of pieces, stuck, replan or done", nil},
		{"stuck and replan", `{"stuck":"why","replan":{"reason":"r","plan":"p"}}`, 4, "exactly one of pieces, stuck, replan or done", nil},
		{"blank stuck beside pieces", `{"failures":{"task test":1,"task lint":1},"pieces":[{"instruction":"x"}],"stuck":"   "}`, 4, "",
			func(t *testing.T, n Next) {
				if n.Stuck != "" || len(n.Pieces) != 1 || n.Replan != nil {
					t.Errorf("got %+v", n)
				}
			}},
		{"empty replan beside pieces", `{"failures":{"task test":1,"task lint":1},"pieces":[{"instruction":"x"}],"replan":{"reason":" ","plan":""}}`, 4, "",
			func(t *testing.T, n Next) {
				if n.Replan != nil || len(n.Pieces) != 1 {
					t.Errorf("got %+v", n)
				}
			}},
		{"blank stuck alone", `{"stuck":"  "}`, 4, "exactly one of pieces, stuck, replan or done", nil},
		{"empty replan alone", `{"replan":{}}`, 4, "exactly one of pieces, stuck, replan or done", nil},
		{"none of them", `{"failures":{}}`, 4, "exactly one of pieces, stuck, replan or done", nil},
		{"too many pieces", `{"pieces":[{"instruction":"a"},{"instruction":"b"},{"instruction":"c"}]}`, 2, "pieces: 3 pieces, at most 2", nil},
		{"failure for a gate that is not red", `{"failures":{"task fmt":1},"pieces":[{"instruction":"a"}]}`, 4, `failures["task fmt"]: not a red gate`, nil},
		{"negative count", `{"failures":{"task test":-1,"task lint":1},"pieces":[{"instruction":"a"}]}`, 4, `failures["task test"]: -1 is below 1`, nil},
		{"a red gate left out", `{"failures":{"task test":2},"pieces":[{"instruction":"a"}]}`, 4, `failures["task lint"]: missing`, nil},
		{"no failures at all", `{"pieces":[{"instruction":"a"}]}`, 4, `failures["task test"]: missing`, nil},
		{"a red gate with 0", `{"failures":{"task test":0,"task lint":1},"pieces":[{"instruction":"a"}]}`, 4, `failures["task test"]: 0 is below 1`, nil},
		{"a left out gate on stuck", `{"failures":{"task test":1},"stuck":"why"}`, 4, `failures["task lint"]: missing`, nil},
		{"empty instruction", `{"pieces":[{"instruction":"  ","area":"a"}]}`, 4, "pieces[0].instruction: is empty", nil},
		{"replan without a plan", `{"replan":{"reason":"r","plan":""}}`, 4, "replan.plan: is empty", nil},
		{"replan without a reason", `{"replan":{"reason":"","plan":"p"}}`, 4, "replan.reason: is empty", nil},
		{"steps without pieces", `{"stuck":"why","steps":["a"]}`, 4, "steps: only with pieces", nil},
		{"an empty step", `{"pieces":[{"instruction":"a"}],"steps":["a"," "]}`, 4, "steps[1]: is empty", nil},
		{"no object", "I think we should fix the tests.", 4, "no JSON object", nil},
		{"wrong shape", `{"pieces":"fix it"}`, 4, "not in the shape asked for", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n, err := ParseNext(c.final, red, c.max)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want one with %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			c.check(t, n)
		})
	}
}

func TestParseConflictAndIntegrity(t *testing.T) {
	c, err := ParseConflict("```json\n" + `{"redo":true,"instruction":"redo it on the merged head"}` + "\n```")
	if err != nil || !c.Redo || c.Instruction == "" {
		t.Errorf("redo: %+v, %v", c, err)
	}
	c, err = ParseConflict(`drop it: {"redo":false,"instruction":""}`)
	if err != nil || c.Redo {
		t.Errorf("drop: %+v, %v", c, err)
	}
	for final, want := range map[string]string{
		`{"redo":true,"instruction":""}`: "instruction: is empty",
		`{"instruction":"x"}`:            "redo: missing",
		`{"redo":"yes"}`:                 "not in the shape asked for",
		`no JSON here`:                   "no JSON object",
	} {
		if _, err := ParseConflict(final); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseConflict(%q) err = %v, want %q", final, err, want)
		}
	}

	i, err := ParseIntegrity(`{"findings":[]}`)
	if err != nil || len(i.Findings) != 0 {
		t.Errorf("empty findings: %+v, %v", i, err)
	}
	i, err = ParseIntegrity("Found one.\n```\n" + `{"findings":[{"file":"a_test.go","problem":"skips a test"}]}` + "\n```")
	if err != nil || len(i.Findings) != 1 || i.Findings[0].File != "a_test.go" {
		t.Errorf("one finding: %+v, %v", i, err)
	}
	for final, want := range map[string]string{
		`{}`:                          "findings: missing",
		`{"findings":null}`:           "findings: missing",
		`{"findings":[{"file":"a"}]}`: "findings[0].problem: is empty",
		`{"findings":"none"}`:         "not in the shape asked for",
		`all is well`:                 "no JSON object",
	} {
		if _, err := ParseIntegrity(final); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseIntegrity(%q) err = %v, want %q", final, err, want)
		}
	}
}

func rec(pass int, kind, body string) Record {
	return Record{Time: time.Date(2026, 12, 16, 10, pass, 0, 0, time.UTC), Pass: pass, Kind: kind, Decision: json.RawMessage(body)}
}

func TestDecisionLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "decisions.jsonl")
	if got, err := Read(path); err != nil || len(got) != 0 {
		t.Fatalf("Read of a missing file = %v, %v", got, err)
	}
	if _, ok, err := Last(path, 1, "next"); ok || err != nil {
		t.Fatalf("Last of a missing file = %v, %v", ok, err)
	}
	want := []Record{rec(1, "next", `{"pieces":[]}`), rec(1, "integrity", `{"findings":[]}`), rec(2, "next", `{"stuck":"x"}`)}
	for _, r := range want {
		if err := Append(path, r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Read(path)
	if err != nil || len(got) != 3 {
		t.Fatalf("Read = %v, %v", got, err)
	}
	for i := range want {
		if !got[i].Time.Equal(want[i].Time) || got[i].Pass != want[i].Pass || got[i].Kind != want[i].Kind || string(got[i].Decision) != string(want[i].Decision) {
			t.Errorf("record %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	d, ok, err := Last(path, 2, "next")
	if err != nil || !ok || string(d) != `{"stuck":"x"}` {
		t.Errorf("Last(2, next) = %s, %v, %v", d, ok, err)
	}
	if _, ok, _ := Last(path, 2, "integrity"); ok {
		t.Error("Last found a decision that was never made")
	}
	if d, ok, _ := Last(path, 1, "integrity"); !ok || string(d) != `{"findings":[]}` {
		t.Errorf("Last(1, integrity) = %s, %v", d, ok)
	}

	// A torn last line, as a crash in the middle of a write leaves it.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"time":"2026-12-16T10:03:00Z","pass":3,"kind":"ne`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if got, err := Read(path); err != nil || len(got) != 3 {
		t.Fatalf("Read with a torn last line = %d records, %v", len(got), err)
	}
	// The next record is not joined to the torn one.
	if err := Append(path, rec(3, "next", `{"stuck":"y"}`)); err != nil {
		t.Fatal(err)
	}
	got, err = Read(path)
	if err != nil || len(got) != 4 || got[3].Pass != 3 {
		t.Fatalf("Read after an append past a torn line = %v, %v", got, err)
	}

	// A bad line before the last is an error that names it.
	bad := filepath.Join(t.TempDir(), "bad.jsonl")
	text := `{"time":"2026-12-16T10:01:00Z","pass":1,"kind":"next","decision":{}}` + "\nnot json\n" +
		`{"time":"2026-12-16T10:02:00Z","pass":2,"kind":"next","decision":{}}` + "\n"
	if err := os.WriteFile(bad, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(bad); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("Read err = %v, want one naming line 2", err)
	}
	if _, _, err := Last(bad, 2, "next"); err == nil {
		t.Error("Last ignored a bad line")
	}
}

// A pass may have several decisions of a kind, each for another commit.
func TestLastAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "decisions.jsonl")
	for _, r := range []Record{
		{Pass: 1, Kind: "integrity", Head: "a", Decision: json.RawMessage(`{"n":1}`)},
		{Pass: 1, Kind: "integrity", Head: "b", Decision: json.RawMessage(`{"n":2}`)},
		{Pass: 1, Kind: "integrity", Head: "a", Decision: json.RawMessage(`{"n":3}`)},
		{Pass: 1, Kind: "next", Decision: json.RawMessage(`{"n":4}`)},
	} {
		if err := Append(path, r); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		pass       int
		kind, head string
		want       string
	}{
		{1, "integrity", "a", `{"n":3}`},
		{1, "integrity", "b", `{"n":2}`},
		{1, "integrity", "c", ""},
		{1, "integrity", "", ""},
		{2, "integrity", "a", ""},
		{1, "next", "", `{"n":4}`},
		{1, "next", "a", ""},
	} {
		got, ok, err := LastAt(path, c.pass, c.kind, c.head)
		if err != nil || ok != (c.want != "") || string(got) != c.want {
			t.Errorf("pass %d, %s at %q: %s, %v, %v, want %q", c.pass, c.kind, c.head, got, ok, err, c.want)
		}
	}
	// Last is of any head.
	if got, ok, err := Last(path, 1, "integrity"); err != nil || !ok || string(got) != `{"n":3}` {
		t.Errorf("Last: %s, %v, %v", got, ok, err)
	}
	if data, err := os.ReadFile(path); err != nil || strings.Count(string(data), `"head"`) != 3 {
		t.Errorf("the log is %s, %v", data, err)
	}
}

func TestAppendSyncsANewLogsDirectory(t *testing.T) {
	// A log in a directory that does not exist yet is created with it.
	path := filepath.Join(t.TempDir(), "a", "b", "decisions.jsonl")
	if err := Append(path, rec(1, "next", `{}`)); err != nil {
		t.Fatal(err)
	}
	if err := Append(path, rec(1, "integrity", `{}`)); err != nil {
		t.Fatal(err)
	}
	if got, err := Read(path); err != nil || len(got) != 2 {
		t.Fatalf("Read = %v, %v", got, err)
	}
}

func TestBrokenJSONIsReportedAsBroken(t *testing.T) {
	const want = "the reply's JSON object could not be read"
	_, err := ParseNext(`{"failures":{"task test":three},"pieces":[{"instruction":"a"}]}`, []string{"task test"}, 4)
	if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "exactly one") {
		t.Errorf("ParseNext err = %v", err)
	}
	// An inner object that is whole must not stand for the broken outer one.
	_, err = ParseNext(`{"pieces":[{"instruction":"a",}],"steps":["x"]}`, nil, 4)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("ParseNext err = %v", err)
	}
	if _, err := ParseConflict(`{"redo":yes,"instruction":"x"}`); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("ParseConflict err = %v", err)
	}
	if _, err := ParseIntegrity(`{"findings":[{"file":"a","problem":oops}]}`); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("ParseIntegrity err = %v", err)
	}
}

func TestTheAnswerIsTheLastObject(t *testing.T) {
	red := []string{"task test"}
	answer := `{"failures":{"task test":2},"pieces":[{"instruction":"fix a"}]}`
	example := `{"failures":{},"stuck":"<why the owner must look>"}`
	for name, final := range map[string]string{
		"prose brace before a bare object":  "I'll use the {pieces} form.\n" + answer,
		"prose brace before a fence":        "I'll use the {pieces} form.\n```json\n" + answer + "\n```",
		"an example fence, then the answer": "Not this:\n```json\n" + example + "\n```\nThis:\n```json\n" + answer + "\n```",
		"an example, then the answer":       "Not this: " + example + "\nThis: " + answer,
	} {
		n, err := ParseNext(final, red, 4)
		if err != nil || len(n.Pieces) != 1 || n.Stuck != "" {
			t.Errorf("%s: %+v, %v", name, n, err)
		}
	}
	if _, err := ParseNext("Use {x} or {{ }}, not JSON.", red, 4); err == nil || !strings.Contains(err.Error(), "no JSON object") {
		t.Errorf("prose with braces: err = %v", err)
	}
	if _, err := ParseNext("My answer: "+`{"pieces":[{"instruction":"a"}],"stuck":oops}`, red, 4); err == nil ||
		!strings.Contains(err.Error(), "could not be read") || strings.Contains(err.Error(), "exactly one") {
		t.Errorf("broken final object: err = %v", err)
	}
	if _, err := ParseConflict("Not this: {x}\n" + `{"redo":false,"instruction":""}`); err != nil {
		t.Errorf("ParseConflict with a brace in prose: %v", err)
	}
	if _, err := ParseIntegrity("See {file}.\n```json\n" + `{"findings":[]}` + "\n```"); err != nil {
		t.Errorf("ParseIntegrity with a brace in prose: %v", err)
	}
}

func TestSummary(t *testing.T) {
	rec := func(kind, decision string) Record { return Record{Kind: kind, Decision: json.RawMessage(decision)} }
	for _, c := range []struct {
		r    Record
		want string
	}{
		{rec("next", `{"pieces":[{"instruction":"a"},{"instruction":"b"}]}`), "2 pieces"},
		{rec("next", `{"pieces":[{"instruction":"a"}]}`), "1 piece"},
		{rec("next", `{"replan":{"reason":"the gate\ncannot pass","plan":"x"}}`), "replan: the gate cannot pass"},
		{rec("next", `{"stuck":"no way on"}`), "stuck: no way on"},
		{rec("next", `{"done":"all criteria\nare met"}`), "done: all criteria are met"},
		{rec("integrity", `{"findings":[]}`), "clean"},
		{rec("integrity", `{"findings":[{"file":"a","problem":"p"},{"file":"b","problem":"q"}]}`), "2 findings"},
		{rec("conflict-2", `{"redo":true,"instruction":"again on the merged head"}`), "redo: again on the merged head"},
		{rec("conflict-2", `{"redo":false}`), "drop"},
		{rec("next", `not json`), "a decision that cannot be read"},
	} {
		if got := c.r.Summary(); got != c.want {
			t.Errorf("%s %s: summary = %q, want %q", c.r.Kind, c.r.Decision, got, c.want)
		}
	}
}

func TestLastReplan(t *testing.T) {
	next := func(d string) Record { return Record{Kind: "next", Decision: json.RawMessage(d)} }
	replan := next(`{"replan":{"reason":"the gate is wrong","plan":"x"}}`)
	pieces := next(`{"pieces":[{"instruction":"a"}]}`)
	integrity := Record{Kind: "integrity", Decision: json.RawMessage(`{"findings":[]}`)}
	if got := LastReplan([]Record{pieces, replan, integrity}); got != "the gate is wrong" {
		t.Errorf("a replan then an integrity check: %q", got)
	}
	if got := LastReplan([]Record{replan, pieces}); got != "" {
		t.Errorf("a replan that was followed by pieces: %q", got)
	}
	if got := LastReplan(nil); got != "" {
		t.Errorf("no records: %q", got)
	}
}

// Only the integrity check has a transcript for each head.
func TestTranscriptName(t *testing.T) {
	for _, c := range []struct{ kind, head, want string }{
		{"next", "", "manager-next"},
		{"conflict-2", "", "manager-conflict-2"},
		{"integrity", "0123456789abcdef0123", "manager-integrity-0123456789ab"},
		{"integrity", "abc", "manager-integrity-abc"},
	} {
		if got := TranscriptName(c.kind, c.head); got != c.want {
			t.Errorf("TranscriptName(%q, %q) = %q, want %q", c.kind, c.head, got, c.want)
		}
		if got := (Record{Kind: c.kind, Head: c.head}).Transcript(); got != c.want {
			t.Errorf("Record.Transcript() = %q, want %q", got, c.want)
		}
	}
}
