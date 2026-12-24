package tools

import (
	"encoding/json"
	"strings"
	"testing"

	"hal9001/internal/sandbox"
	"hal9001/internal/spec"
)

func TestShellFileAccess(t *testing.T) {
	for want, commands := range map[string][]string{
		useEditTools: {
			"sed -i 's/a/b/' f.go",
			"sed -i.bak -e 's/a/b/' f.go",
			"sed -Ei 's/a/b/' f.go",
			"sed -e 's/a/b/' -i f.go",
			"sed --in-place 's/a/b/' f.go",
			"perl -pi -e 's/a/b/' f.go",
			"perl -i -pe 's/a/b/' f.go",
			"cat > f.go <<'EOF'\npackage x\nEOF",
			"cat <<EOF >> f.go\nx\nEOF",
			"echo hi > f.txt",
			`printf '%s\n' "$X" >> "$DIR/f.txt"`,
			"cat a b > c",
			"{ echo a; echo b; } > f",
			"echo hi | tee f.txt",
			"echo hi | sudo tee -a /etc/hosts > /dev/null",
			"tee f.txt <<EOF\nx\nEOF",
			"cd sub && go build ./... && echo done > f",
			"for i in 1 2; do echo $i >> f; done",
			`bash -lc "echo hi > f.txt"`,
		},
		useReadTools: {
			"cat f.go",
			"cd /tmp/x && cat f.go",
			"/bin/cat 'my file'",
			"cat < f.go",
			"cat -- -odd",
			"head -20 f.go",
			"head -n 20 f.go",
			"tail -n +5 f.go",
			"sed -n '1,20p' f.go",
			"sed -ne 1,20p f.go",
			"nl -ba f.go",
			"less f.go",
			"cat f.go | head -50",
			"nl -ba f.go | sed -n '10,20p'",
			"for f in *.go; do cat $f; done",
			"go vet ./... || cat log",
			"sh -c 'cat f.go'",
		},
		"": {
			"go test ./... > out.log 2>&1",
			"go test ./... | tee out.log",
			"go test ./... | tail -20",
			"go test ./... 2>&1 | sed -n '1,40p'",
			"echo hi",
			"echo hi >&2",
			"echo hi 2> err.log",
			"echo hi > /dev/null",
			"cat /proc/cpuinfo",
			"cat f.json | jq .x",
			"cat f.txt | wc -l",
			"head -1 f.csv | tr , '\\n'",
			"V=$(cat VERSION) && echo $V",
			"docker login --password-stdin < token",
			"tail -f server.log",
			"sed 's/a/b/' f.go",
			"perl -Mstrict -ne 'print' f",
			`git commit -m "use cat f.go > g"`,
			"git commit -F - <<EOF\ncat f\nEOF",
			"python3 - <<EOF\nprint(1)\nEOF",
			"grep -n x f.go",
			"cp a b && mv b c && rm c",
			"gofmt -w f.go && git apply p.diff",
			"cat 'unterminated",
			"",
		},
	} {
		for _, c := range commands {
			got := shellFileAccess(c)
			if want == "" && got != "" || !strings.Contains(got, want) {
				t.Errorf("%q: got %q, want %q", c, got, want)
			}
		}
	}
}

// The guard comes before the sandbox's approval policy: even with approval auto the command is refused.
func TestShellPolicyRefusesFileAccess(t *testing.T) {
	policy, err := sandbox.NewPolicy(spec.Sandbox{Approval: spec.ApprovalAuto})
	if err != nil {
		t.Fatal(err)
	}
	raw := json.RawMessage(`{"command":"cat f.go"}`)
	st := &sandboxTools{name: "local", policy: policy, guardFiles: true}
	if v, why := st.shellPolicy(raw); v != VerdictDeny || !strings.Contains(why, useReadTools) {
		t.Errorf("guarded: %v %q", v, why)
	}
	st.guardFiles = false
	if v, _ := st.shellPolicy(raw); v != VerdictAllow {
		t.Errorf("not guarded: %v", v)
	}
}
