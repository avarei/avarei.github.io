// Command gendocs extracts the documentation of kro's CEL libraries from the
// kro module's source, so the playground's function reference follows the kro
// version in go.mod without hand-written docs.
//
// It reads pkg/cel/library (one constructor per library, returning
// cel.EnvOption, whose doc comment documents the library and whose file holds
// its cel.Function declarations) and pkg/cel/environment.go (the order the
// libraries are installed in). Run it from kro/wasm, without GOOS=js:
//
//	go run ./gendocs -o kro_docs.json
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/doc/comment"
	"go/parser"
	"go/token"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const kroModule = "github.com/kubernetes-sigs/kro"

type Function struct {
	Name     string   `json:"name"`    // as declared, e.g. "newCondition"
	Display  string   `json:"display"` // as written in CEL, e.g. "runtime.newCondition"
	Doc      []string `json:"doc,omitempty"`
	Sigs     []string `json:"sigs,omitempty"`
	Examples []string `json:"examples,omitempty"`
}

type Group struct {
	Name      string      `json:"name"`
	File      string      `json:"file"`
	URL       string      `json:"url"`
	Intro     []string    `json:"intro,omitempty"`
	Functions []*Function `json:"functions"`
}

type Docs struct {
	Version string   `json:"version"`
	Groups  []*Group `json:"groups"`
}

func main() {
	out := flag.String("o", "kro_docs.json", "output file")
	flag.Parse()

	dir, version := kroDir()
	libDir := filepath.Join(dir, "pkg", "cel", "library")
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, libDir, func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, parser.ParseComments)
	if err != nil {
		log.Fatal(err)
	}
	pkg, ok := pkgs["library"]
	if !ok {
		log.Fatalf("no package library in %s", libDir)
	}

	consts := stringConsts(pkg)
	order := libraryOrder(filepath.Join(dir, "pkg", "cel", "environment.go"))

	var groups []*Group
	for path, file := range pkg.Files {
		for _, d := range file.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || !fd.Name.IsExported() || !returnsEnvOption(fd) {
				continue
			}
			base := filepath.Base(path)
			g := &Group{
				Name: strings.ToLower(fd.Name.Name),
				File: base,
				URL:  fmt.Sprintf("https://github.com/kubernetes-sigs/kro/blob/%s/pkg/cel/library/%s", version, base),
			}
			g.Functions = declaredFunctions(file, consts)
			if len(g.Functions) == 0 {
				continue
			}
			if fd.Doc != nil {
				distribute(g, fd.Doc.Text())
			}
			groups = append(groups, g)
		}
	}
	sort.SliceStable(groups, func(i, j int) bool {
		return rank(groups[i], order) < rank(groups[j], order)
	})

	b, err := json.MarshalIndent(Docs{Version: version, Groups: groups}, "", "  ")
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(*out, append(b, '\n'), 0o644); err != nil {
		log.Fatal(err)
	}
	n := 0
	for _, g := range groups {
		n += len(g.Functions)
	}
	fmt.Printf("gendocs: kro %s, %d libraries, %d functions -> %s\n", version, len(groups), n, *out)
}

// kroDir locates the kro module the playground is built against: the version
// go.mod selects, downloaded into the module cache if it is not there yet.
// (go list -m leaves .Dir empty for a module that is not in the cache, as on
// a fresh CI runner, because building gendocs itself does not need kro.)
func kroDir() (dir, version string) {
	cmd := exec.Command("go", "mod", "download", "-json", kroModule)
	cmd.Env = append(os.Environ(), "GOOS=", "GOARCH=")
	cmd.Stderr = os.Stderr
	b, err := cmd.Output()
	var m struct{ Dir, Version, Error string }
	if jerr := json.Unmarshal(b, &m); jerr != nil && err == nil {
		err = jerr
	}
	if m.Error != "" {
		log.Fatalf("go mod download %s: %s", kroModule, m.Error)
	}
	if err != nil {
		log.Fatalf("go mod download %s: %v", kroModule, err)
	}
	if m.Dir == "" || m.Version == "" {
		log.Fatalf("go mod download %s: no directory or version in %q", kroModule, b)
	}
	return m.Dir, m.Version
}

func returnsEnvOption(fd *ast.FuncDecl) bool {
	r := fd.Type.Results
	if r == nil || len(r.List) != 1 {
		return false
	}
	sel, ok := r.List[0].Type.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "EnvOption"
}

func stringConsts(pkg *ast.Package) map[string]string {
	m := map[string]string{}
	for _, f := range pkg.Files {
		ast.Inspect(f, func(n ast.Node) bool {
			vs, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			for i, name := range vs.Names {
				if i < len(vs.Values) {
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if s, err := strconv.Unquote(lit.Value); err == nil {
							m[name.Name] = s
						}
					}
				}
			}
			return true
		})
	}
	return m
}

func stringArg(e ast.Expr, consts map[string]string) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind == token.STRING {
			s, err := strconv.Unquote(x.Value)
			return s, err == nil
		}
	case *ast.Ident:
		s, ok := consts[x.Name]
		return s, ok
	}
	return "", false
}

func isCelCall(call *ast.CallExpr, name string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == "cel"
}

// declaredFunctions finds cel.Function("name", ...) calls in a file. When the
// file also declares a variable (cel.Variable) and a function only has member
// overloads, the function is shown as a method of that variable
// (runtime.newCondition).
func declaredFunctions(file *ast.File, consts map[string]string) []*Function {
	variable := ""
	ast.Inspect(file, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && isCelCall(call, "Variable") && len(call.Args) > 0 {
			if s, ok := stringArg(call.Args[0], consts); ok {
				variable = s
			}
		}
		return true
	})
	var fns []*Function
	seen := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || !isCelCall(call, "Function") || len(call.Args) == 0 {
			return true
		}
		name, ok := stringArg(call.Args[0], consts)
		if !ok || seen[name] {
			return true
		}
		seen[name] = true
		member, global := false, false
		for _, a := range call.Args[1:] {
			if c, ok := a.(*ast.CallExpr); ok {
				member = member || isCelCall(c, "MemberOverload")
				global = global || isCelCall(c, "Overload")
			}
		}
		display := name
		if variable != "" && member && !global {
			display = variable + "." + name
		}
		fns = append(fns, &Function{Name: name, Display: display})
		return true
	})
	return fns
}

// libraryOrder returns the library constructors in the order kro installs
// them (library.Random(), library.Maps(), ... in environment.go).
func libraryOrder(path string) []string {
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		return nil
	}
	var order []string
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "library" {
					order = append(order, sel.Sel.Name)
				}
			}
		}
		return true
	})
	return order
}

func rank(g *Group, order []string) int {
	for i, o := range order {
		if strings.EqualFold(o, strings.Fields(g.Name)[0]) {
			return i
		}
	}
	return len(order)
}

// ---- doc comment splitting ----

var (
	junkSuffix = regexp.MustCompile("`\\},?\\s*$")
	yamlPrefix = regexp.MustCompile(`^[A-Za-z_][\w.-]*:\s+(\$\{.*)$`)
	skipParas  = map[string]bool{"examples:": true, "example usage:": true, "example:": true, "library functions:": true}
)

// distribute splits a library's doc comment into an intro and per-function
// docs. A section starts at a heading naming a function ("# SetAtIndex") or a
// paragraph that starts with a function's name ("hash.md5() computes ...").
// Code lines go to the function they call, or to the current section.
func distribute(g *Group, text string) {
	doc := new(comment.Parser).Parse(text)
	var cur *Function

	addPara := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || skipParas[strings.ToLower(s)] {
			return
		}
		if cur == nil {
			g.Intro = append(g.Intro, s)
		} else {
			cur.Doc = append(cur.Doc, s)
		}
	}

	for _, b := range doc.Content {
		switch x := b.(type) {
		case *comment.Heading:
			h := plain(x.Text)
			if f := byHeading(g, h); f != nil {
				cur = f
			} else {
				cur = nil
				addPara(h)
			}
		case *comment.Paragraph:
			var pieces []string
			for _, p := range splitParagraph(rawText(x.Text)) {
				// only a sentence naming a function starts a new paragraph
				if n := len(pieces); n > 0 && byLeadingName(g, p) == nil && !strings.HasPrefix(p, "• ") && !strings.Contains(pieces[n-1], "\n•") {
					pieces[n-1] += " " + p
					continue
				}
				pieces = append(pieces, p)
			}
			for _, p := range pieces {
				if f := byLeadingName(g, p); f != nil {
					cur = f
					if isSignature(p) && !strings.Contains(p, ". ") {
						cur.Sigs = appendUnique(cur.Sigs, strings.ReplaceAll(p, "→", "->"))
						continue
					}
				}
				addPara(p)
			}
		case *comment.List:
			var items []string
			for _, it := range x.Items {
				var parts []string
				for _, c := range it.Content {
					if p, ok := c.(*comment.Paragraph); ok {
						parts = append(parts, plain(p.Text))
					}
				}
				items = append(items, "• "+strings.Join(parts, " "))
			}
			addPara(strings.Join(items, "\n"))
		case *comment.Code:
			for _, line := range strings.Split(x.Text, "\n") {
				line = strings.TrimSpace(junkSuffix.ReplaceAllString(line, ""))
				if line == "" {
					continue
				}
				if m := yamlPrefix.FindStringSubmatch(line); m != nil {
					line = m[1]
				}
				target := byCall(g, line)
				if target == nil {
					target = cur
				}
				if target == nil {
					continue
				}
				if isSignature(line) {
					target.Sigs = appendUnique(target.Sigs, strings.ReplaceAll(line, "→", "->"))
				} else {
					target.Examples = appendUnique(target.Examples, line)
				}
			}
		}
	}
}

func isSignature(line string) bool {
	if strings.Contains(line, "==") {
		return false
	}
	return strings.Contains(line, "->") || strings.Contains(line, "→")
}

func short(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[i+1:]
	}
	return name
}

func norm(s string) string {
	return strings.ToLower(strings.NewReplacer(" ", "", "_", "", "-", "").Replace(s))
}

func byHeading(g *Group, h string) *Function {
	for _, f := range g.Functions {
		if norm(h) == norm(short(f.Name)) || norm(h) == norm(f.Display) {
			return f
		}
	}
	return nil
}

func byLeadingName(g *Group, p string) *Function {
	var best *Function
	bestLen := 0
	for _, f := range g.Functions {
		for _, n := range []string{f.Display, f.Name} {
			if strings.HasPrefix(p, n) && len(n) > bestLen {
				rest := p[len(n):]
				if rest == "" || rest[0] == '(' || rest[0] == ' ' {
					best, bestLen = f, len(n)
				}
			}
		}
	}
	return best
}

func byCall(g *Group, line string) *Function {
	var best *Function
	bestPos := len(line) + 1
	for _, f := range g.Functions {
		for _, n := range []string{f.Display, f.Name} {
			re := regexp.MustCompile(`(^|[^A-Za-z0-9_])` + regexp.QuoteMeta(n) + `\s*\(`)
			if loc := re.FindStringIndex(line); loc != nil && loc[0] < bestPos {
				best, bestPos = f, loc[0]
			}
		}
	}
	return best
}

func appendUnique(list []string, s string) []string {
	for _, x := range list {
		if x == s {
			return list
		}
	}
	return append(list, s)
}

// splitParagraph turns a paragraph into display paragraphs: lines starting
// with "- " become bullets, and a sentence that starts with a function name
// begins a new paragraph so it can be attributed to that function.
func splitParagraph(raw string) []string {
	var out []string
	var prose []string
	var bullets []string
	flush := func() {
		if len(prose) > 0 {
			out = append(out, splitSentences(strings.Join(prose, " "))...)
			prose = nil
		}
		if len(bullets) > 0 {
			if len(out) > 0 && strings.HasSuffix(out[len(out)-1], ":") {
				out[len(out)-1] += "\n" + strings.Join(bullets, "\n")
			} else {
				out = append(out, strings.Join(bullets, "\n"))
			}
			bullets = nil
		}
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "- ") {
			if len(prose) > 0 {
				out = append(out, splitSentences(strings.Join(prose, " "))...)
				prose = nil
			}
			bullets = append(bullets, "• "+strings.TrimSpace(line[2:]))
			continue
		}
		if len(bullets) > 0 {
			flush()
		}
		if line != "" {
			prose = append(prose, line)
		}
	}
	flush()
	return out
}

var sentenceStart = regexp.MustCompile(`\. ([a-z][A-Za-z0-9_.]*\(?)`)

// splitSentences splits before sentences that start with a lower-case
// identifier, the way kro writes "condition looks up ..." after
// "newCondition constructs ...". byLeadingName decides whether it is a
// function; other splits are joined back.
func splitSentences(p string) []string {
	idx := sentenceStart.FindAllStringSubmatchIndex(p, -1)
	if len(idx) == 0 {
		return []string{p}
	}
	var out []string
	last := 0
	for _, m := range idx {
		out = append(out, p[last:m[0]+1])
		last = m[2]
	}
	return append(out, p[last:])
}

func rawText(text []comment.Text) string {
	var sb strings.Builder
	var walk func([]comment.Text)
	walk = func(ts []comment.Text) {
		for _, t := range ts {
			switch x := t.(type) {
			case comment.Plain:
				sb.WriteString(string(x))
			case comment.Italic:
				sb.WriteString(string(x))
			case *comment.Link:
				walk(x.Text)
			case *comment.DocLink:
				walk(x.Text)
			}
		}
	}
	walk(text)
	return sb.String()
}

func plain(text []comment.Text) string {
	var sb strings.Builder
	var walk func([]comment.Text)
	walk = func(ts []comment.Text) {
		for _, t := range ts {
			switch x := t.(type) {
			case comment.Plain:
				sb.WriteString(string(x))
			case comment.Italic:
				sb.WriteString(string(x))
			case *comment.Link:
				walk(x.Text)
			case *comment.DocLink:
				walk(x.Text)
			}
		}
	}
	walk(text)
	return strings.Join(strings.Fields(sb.String()), " ")
}
