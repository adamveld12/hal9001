package tools

import (
	"path"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// shellFileAccess reports why an agent should have used a file tool instead of command: the first simple command in it
// that prints a file to the agent or writes text to a file. "" means there is none.
//
// It steers agents to the file tools, it does not confine them: a script or an interpreter one-liner can still do
// both. Commands that process a file (`jq . f`, `cat f | wc -l`), save the output of a program (`go test > log`) or
// move whole files are not file access in this sense. A command that does not parse is left to the shell to refuse.
func shellFileAccess(command string) string {
	f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		return ""
	}
	g := &fileGuard{}
	g.walk(f, false)
	return g.why
}

const (
	useEditTools = "use the built-in edit tools instead (fs_write)"
	useReadTools = "use the built-in read tools instead (fs_read)"
	guardNote    = ". Nothing in this command was run. The file tools reach only the sandbox workdir, so keep the files you work on inside it."
)

// fileGuard looks for file access in a parsed command and keeps the first it finds.
type fileGuard struct{ why string }

func (g *fileGuard) edits(what string) {
	if g.why == "" {
		g.why = what + " writes a file: " + useEditTools + guardNote
	}
}

func (g *fileGuard) reads(what string) {
	if g.why == "" {
		g.why = what + " reads a file: " + useReadTools + guardNote
	}
}

// walk checks everything below n. consumed says that the output of n does not reach the agent as it is: another
// command, a variable or a file takes it, so printing a file there is no read by the agent.
func (g *fileGuard) walk(n syntax.Node, consumed bool) {
	syntax.Walk(n, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.CmdSubst:
			g.stmts(n.Stmts, true)
			return false
		case *syntax.ProcSubst:
			g.stmts(n.Stmts, true)
			return false
		case *syntax.Stmt:
			g.stmt(n, consumed)
			return false
		}
		return g.why == ""
	})
}

func (g *fileGuard) stmts(list []*syntax.Stmt, consumed bool) {
	for _, s := range list {
		g.stmt(s, consumed)
	}
}

func (g *fileGuard) stmt(s *syntax.Stmt, consumed bool) {
	var input bool // reads a file through <
	for _, r := range s.Redirs {
		switch r.Op {
		case syntax.RdrIn:
			input = input || isFile(r.Word)
		case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.RdrAll, syntax.AppAll:
			if r.N != nil && r.N.Value != "1" {
				continue // stderr or another descriptor
			}
			consumed = true
			if isFile(r.Word) && producesText(s) {
				g.edits("`" + r.Op.String() + " " + wordText(r.Word) + "`")
			}
		}
		g.walk(r, consumed)
	}
	switch c := s.Cmd.(type) {
	case nil:
	case *syntax.CallExpr:
		g.call(c, s, input, consumed)
		g.walk(c, consumed)
	case *syntax.BinaryCmd:
		if c.Op != syntax.Pipe && c.Op != syntax.PipeAll {
			g.walk(c, consumed)
			return
		}
		stages := pipeline(s)
		for i, stage := range stages {
			if i > 0 && producesText(stages[i-1]) {
				g.tee(stage)
			}
			// `cat f | head` still prints the file; `cat f | jq .x` does not.
			g.stmt(stage, consumed || !allPagers(stages[i+1:]))
		}
	default:
		g.walk(c, consumed)
	}
}

// call checks one simple command.
func (g *fileGuard) call(c *syntax.CallExpr, s *syntax.Stmt, input, consumed bool) {
	name, args := commandOf(c)
	switch {
	case name == "sed" && hasInPlaceFlag(args, "efl"), name == "perl" && hasInPlaceFlag(args, "eEMmIFCDx"):
		g.edits("`" + name + " -i`")
	case hasHeredoc(s):
		g.tee(s)
	case isShell(name):
		// sh -c 'cat f': the script is one of the arguments.
		if i := slices.IndexFunc(args, func(a string) bool { return isFlag(a) && !strings.HasPrefix(a, "--") && strings.HasSuffix(a, "c") }); i >= 0 && i+1 < len(args) && g.why == "" {
			if f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(args[i+1]), ""); err == nil {
				g.walk(f, consumed)
			}
		}
	}
	if consumed {
		return
	}
	if files, ok := pagerFiles(name, args); ok && (input || slices.ContainsFunc(files, isFilePath)) {
		g.reads("`" + name + "`")
	}
}

// tee reports a tee that writes the text it is given to a file.
func (g *fileGuard) tee(s *syntax.Stmt) {
	c, ok := s.Cmd.(*syntax.CallExpr)
	if !ok {
		return
	}
	if name, args := commandOf(c); name == "tee" && slices.ContainsFunc(args, func(a string) bool { return !isFlag(a) && isFilePath(a) }) {
		g.edits("`tee`")
	}
}

// pipeline returns the stages of the pipeline s, left to right.
func pipeline(s *syntax.Stmt) []*syntax.Stmt {
	if b, ok := s.Cmd.(*syntax.BinaryCmd); ok && (b.Op == syntax.Pipe || b.Op == syntax.PipeAll) {
		return append(pipeline(b.X), pipeline(b.Y)...)
	}
	return []*syntax.Stmt{s}
}

// producesText reports whether s only prints text that its command line spells out or copies from files, so that
// redirecting it to a file writes that file by hand.
func producesText(s *syntax.Stmt) bool {
	all := func(list []*syntax.Stmt) bool {
		return len(list) > 0 && !slices.ContainsFunc(list, func(s *syntax.Stmt) bool { return !producesText(s) })
	}
	switch c := s.Cmd.(type) {
	case *syntax.CallExpr:
		name, _ := commandOf(c)
		return name == "echo" || name == "printf" || name == "cat"
	case *syntax.Block:
		return all(c.Stmts)
	case *syntax.Subshell:
		return all(c.Stmts)
	}
	return false
}

// allPagers reports whether every stage passes its input on as it is or in part.
func allPagers(stages []*syntax.Stmt) bool {
	return !slices.ContainsFunc(stages, func(s *syntax.Stmt) bool {
		c, ok := s.Cmd.(*syntax.CallExpr)
		if !ok {
			return true
		}
		_, pager := pagerFiles(commandOf(c))
		return !pager
	})
}

// pagerValueFlags are the commands that print files, each with its short flags that take a value.
var pagerValueFlags = map[string]string{
	"cat": "", "head": "nc", "tail": "nc", "nl": "bdfhilnsvw", "less": "", "more": "", "bat": "rlHm", "batcat": "rlHm",
}

// pagerFiles returns the file operands of a command that prints files; ok is false for any other command. Following a
// growing file (tail -f) has no counterpart in the file tools and does not count.
func pagerFiles(name string, args []string) (files []string, ok bool) {
	if name == "sed" {
		return sedPrintFiles(args)
	}
	valueFlags, ok := pagerValueFlags[name]
	if !ok || name == "tail" && slices.ContainsFunc(args, func(a string) bool {
		return strings.HasPrefix(a, "--follow") || isFlag(a) && !strings.HasPrefix(a, "--") && strings.ContainsAny(a, "fF")
	}) {
		return nil, false
	}
	return operands(args, valueFlags), true
}

// sedPrintFiles returns the file operands of `sed -n SCRIPT FILE...`, the form that prints a range of lines.
func sedPrintFiles(args []string) (files []string, ok bool) {
	var quiet, script bool
	for _, a := range args {
		switch {
		case a == "--quiet" || a == "--silent":
			quiet = true
		case strings.HasPrefix(a, "--expression") || strings.HasPrefix(a, "--file"):
			script = true
		case isFlag(a) && !strings.HasPrefix(a, "--"):
			quiet = quiet || strings.Contains(a, "n")
			script = script || strings.ContainsAny(a, "ef")
		}
	}
	files = operands(args, "efl")
	if !script && len(files) > 0 {
		files = files[1:]
	}
	return files, quiet
}

// operands returns the arguments that are neither flags nor the value of a short flag in valueFlags.
func operands(args []string, valueFlags string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return append(out, args[i+1:]...)
		case !isFlag(a):
			out = append(out, a)
		case !strings.HasPrefix(a, "--") && strings.IndexAny(a[1:], valueFlags) == len(a)-2:
			i++ // the flag ends the argument, so its value is the next one
		}
	}
	return out
}

// hasInPlaceFlag reports whether args have the short flag i or sed's --in-place. In a group of short flags the rest
// after one of valueFlags is its value.
func hasInPlaceFlag(args []string, valueFlags string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return false
		case strings.HasPrefix(a, "--in-place"):
			return true
		case !isFlag(a) || strings.HasPrefix(a, "--"):
			continue
		}
		v := strings.IndexAny(a[1:], valueFlags)
		if in := strings.IndexByte(a[1:], 'i'); in >= 0 && (v < 0 || in < v) {
			return true
		}
		if v == len(a)-2 {
			i++
		}
	}
	return false
}

func isFlag(a string) bool { return len(a) > 1 && a[0] == '-' }

func isShell(name string) bool {
	return name == "sh" || name == "bash" || name == "zsh" || name == "dash"
}

// commandOf returns the name of a simple command, without its directory and without a leading sudo or command, and
// its arguments.
func commandOf(c *syntax.CallExpr) (name string, args []string) {
	for _, w := range c.Args {
		args = append(args, wordText(w))
	}
	for len(args) > 1 && (args[0] == "sudo" || args[0] == "command") {
		args = args[1:]
	}
	if len(args) == 0 {
		return "", nil
	}
	return path.Base(args[0]), args[1:]
}

func hasHeredoc(s *syntax.Stmt) bool {
	return slices.ContainsFunc(s.Redirs, func(r *syntax.Redirect) bool {
		return r.Op == syntax.Hdoc || r.Op == syntax.DashHdoc || r.Op == syntax.WordHdoc
	})
}

func isFile(w *syntax.Word) bool { return w != nil && isFilePath(wordText(w)) }

// isFilePath is false for stdin, devices and kernel files, which the file tools do not serve.
func isFilePath(p string) bool {
	if p == "" || p == "-" {
		return false
	}
	return !slices.ContainsFunc([]string{"/dev/", "/proc/", "/sys/"}, func(dir string) bool { return strings.HasPrefix(p, dir) })
}

// wordText is the text of a word without its quotes. An expansion, whose value is unknown, stands as "$".
func wordText(w *syntax.Word) string {
	var b strings.Builder
	var add func(parts []syntax.WordPart)
	add = func(parts []syntax.WordPart) {
		for _, p := range parts {
			switch p := p.(type) {
			case *syntax.Lit:
				b.WriteString(p.Value)
			case *syntax.SglQuoted:
				b.WriteString(p.Value)
			case *syntax.DblQuoted:
				add(p.Parts)
			default:
				b.WriteByte('$')
			}
		}
	}
	add(w.Parts)
	return b.String()
}
