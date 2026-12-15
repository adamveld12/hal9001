package tools

import (
	"encoding/json"
	"testing"
)

func TestClassifySensitiveCalls(t *testing.T) {
	write := func(path string) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"path": path, "expected_hash": "", "content": "x"})
		return b
	}
	fsWrite := Tool{Sensitive: sensitiveWrite}
	cases := []struct {
		name string
		tool Tool
		args json.RawMessage
		want bool
	}{
		{"plain file", fsWrite, write("notes/a.txt"), false},
		{"dot segment", fsWrite, write("./notes/a.txt"), false},
		{"absolute path", fsWrite, write("/etc/hosts"), true},
		{"parent escape", fsWrite, write("../a.txt"), true},
		{"nested parent", fsWrite, write("a/../../b"), true},
		{"git dir", fsWrite, write(".git/config"), true},
		{"nested dotfile", fsWrite, write("app/.env"), true},
		{"ssh dir", fsWrite, write("home/.ssh/authorized_keys"), true},
		{"pem", fsWrite, write("certs/Server.PEM"), true},
		{"key", fsWrite, write("tls.key"), true},
		{"id_rsa", fsWrite, write("id_rsa.pub"), true},
		{"credentials", fsWrite, write("credentials.json"), true},
		{"secret in dir", fsWrite, write("secrets/a.txt"), true},
		{"similar but fine", fsWrite, write("keyboard.md"), false},
		{"unparseable write", fsWrite, json.RawMessage(`{"nope":1}`), true},
		{"shell is not sensitive", Tool{Sensitive: func(json.RawMessage) string { return "" }}, json.RawMessage(`{"command":"rm -rf x"}`), false},
		{"unrecognized tool", Tool{}, json.RawMessage(`{}`), true},
	}
	for _, c := range cases {
		got, why := Classify(c.tool, c.args)
		if got != c.want || got != (why != "") {
			t.Errorf("%s: Classify = %v, %q; want sensitive=%v", c.name, got, why, c.want)
		}
	}
}
