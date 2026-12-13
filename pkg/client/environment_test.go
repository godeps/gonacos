package client

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseEnvironmentFormatsAndLiteralCommands(t *testing.T) {
	cases := []struct {
		name    string
		format  string
		content string
		want    map[string]string
	}{
		{"JSON strings", "json", `{"API_KEY":"opaque","EMPTY":"","COMMAND":"$(touch /tmp/never)","CERT":"line1\nline2"}`,
			map[string]string{"API_KEY": "opaque", "EMPTY": "", "COMMAND": "$(touch /tmp/never)", "CERT": "line1\nline2"}},
		{"YAML flat scalars", "yaml", "API_KEY: opaque\nCOUNT: 4\nENABLED: true\nRATIO: 1.25\nLITERAL: '${HOME}'\nCERT: |\n  line1\n  line2\n",
			map[string]string{"API_KEY": "opaque", "COUNT": "4", "ENABLED": "true", "RATIO": "1.25", "LITERAL": "${HOME}", "CERT": "line1\nline2\n"}},
		{"dotenv quoting", "dotenv", "# ignored\r\nexport A='${HOME}'\nB=\"first\\nsecond\" # comment\nC=hash#literal\nD=value # comment\nE=$(touch /tmp/never)\nF=`echo never`\nEMPTY=\n",
			map[string]string{"A": "${HOME}", "B": "first\nsecond", "C": "hash#literal", "D": "value", "E": "$(touch /tmp/never)", "F": "`echo never`", "EMPTY": ""}},
		{"single quotes preserve backslashes", "env", `A='first\nsecond'`, map[string]string{"A": `first\nsecond`}},
		{"comment-only dotenv value", "dotenv", "A= # comment\nB=# comment\nC='#literal'", map[string]string{"A": "", "B": "", "C": "#literal"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseEnvironment(tc.content, tc.format)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatal("parsed variables do not match the documented literal-value behavior")
			}
		})
	}
}

func TestParseEnvironmentRejectsAmbiguousInputWithoutLeakingValues(t *testing.T) {
	const secret = "never-print-this-value"
	cases := []struct{ format, content string }{
		{"json", `{"TOKEN":"` + secret + `","TOKEN":"second"}`},
		{"json", `{"TOKEN":null}`},
		{"json", `{"TOKEN":42}`},
		{"json", `{"TOKEN":{"nested":"` + secret + `"}}`},
		{"json", `{"TOKEN":["` + secret + `"]}`},
		{"json", `{"BAD-NAME":"` + secret + `"}`},
		{"json", `{"TOKEN":"` + secret + `"} {}`},
		{"json", `{"TOKEN":"\u0000"}`},
		{"yaml", "TOKEN: " + secret + "\nTOKEN: second\n"},
		{"yaml", "TOKEN:\n  NESTED: " + secret + "\n"},
		{"yaml", "TOKEN: &anchor " + secret + "\nCOPY: *anchor\n"},
		{"yaml", "TOKEN: " + secret + "\n---\nOTHER: value\n"},
		{"yaml", "TOKEN: null\n"},
		{"yaml", "1BAD: " + secret + "\n"},
		{"yaml", "TOKEN: [" + secret + "]\n"},
		{"yaml", "TOKEN: !custom " + secret + "\n"},
		{"dotenv", "TOKEN=" + secret + "\nTOKEN=other\n"},
		{"dotenv", "1TOKEN=" + secret},
		{"dotenv", "TOKEN=\"" + secret + "\nnext line\""},
		{"dotenv", "TOKEN='" + secret + "' trailing"},
		{"dotenv", "TOKEN=\"" + secret + "\\q\""},
		{"dotenv", "TOKEN=" + secret + "\x00"},
		{"", "TOKEN=" + secret},
	}
	for i, tc := range cases {
		got, err := ParseEnvironment(tc.content, tc.format)
		if err == nil || got != nil {
			t.Errorf("case %d: invalid input should fail without a partial result", i)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("case %d: parser error leaked a value", i)
		}
	}
}

func TestMergeEnvironmentPrecedenceAndNoMutation(t *testing.T) {
	base := []string{"PATH=/usr/bin", "DUP=first", "EMPTY=", "DUP=last"}
	values := map[string]string{"NEW": "added", "DUP": "remote", "EMPTY": "remote-value"}
	baseBefore := append([]string(nil), base...)
	for _, tc := range []struct {
		preferLocal bool
		want        []string
	}{
		{false, []string{"PATH=/usr/bin", "DUP=remote", "EMPTY=remote-value", "NEW=added"}},
		{true, []string{"PATH=/usr/bin", "DUP=last", "EMPTY=", "NEW=added"}},
	} {
		got, err := MergeEnvironment(base, values, tc.preferLocal)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("unexpected merge result with preferLocal=%v", tc.preferLocal)
		}
	}
	if !reflect.DeepEqual(base, baseBefore) || values["DUP"] != "remote" {
		t.Fatal("merge changed caller-owned input")
	}
	for _, invalid := range []map[string]string{{"BAD-NAME": "value"}, {"TOKEN": "value\x00"}} {
		if result, err := MergeEnvironment(base, invalid, false); err == nil || result != nil {
			t.Fatal("invalid variables must not produce a partial environment")
		}
	}
	if _, err := MergeEnvironment([]string{"not-an-assignment"}, nil, false); err == nil {
		t.Fatal("malformed inherited environment must fail")
	}
}
