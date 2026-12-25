// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
//
// A command annotated mcp:read-only=true is trusted in two independent places:
// the MCP surface exposes it to agents as safe to call, and workflow_run.go
// injects --dry-run into every workflow step EXCEPT the ones that change
// nothing: read-only and not mcp:writes-files
// (workflowRunStepIsReadOnlyWithRoot). --dry-run itself is honoured in exactly
// one place, internal/client, and only for mutating HTTP methods, so nothing
// outside the HTTP path is covered by it.
//
// A command that wrongly claims read-only therefore both invites an agent to
// run it and performs its writes for real inside a workflow preview. Nothing
// checked the claim: 85 commands asserted it and the only correctness test was
// one line about `items open`. An audit found agent-context creating ~/.zotio
// through loadProfileStore, which no grep would have caught, because the write
// was four calls away in a function named for computing a path.
//
// This test walks the package call graph from each read-only command's RunE and
// requires it to reach no write sink, unless it is named in readOnlyWriters with
// a reason. It fails in both directions, so the allowlist cannot quietly grow
// stale as commands change.
//
// The MCP spec's readOnlyHint means "does not modify its environment", which is
// stricter than the in-repo meaning below. A readOnlyWriters command therefore
// also carries the production annotation mcp:writes-files=true, which the MCP
// surfaces read to advertise readOnlyHint=false and destructiveHint=true. The
// test requires the annotation and the allowlist to name the same commands.
//
// The walk follows every reference to a package function or concrete method,
// called or taken as a value, so it needs type information: the package is
// type-checked with empty stand-ins for its imports, which resolves everything
// declared here. A RunE it cannot resolve to a body fails the test.
//
// Limits worth knowing: reachability through interface methods and function
// variables is not resolved, so a pass is strong evidence rather than proof.

package cli

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// readOnlyWriters are commands that reach a write sink and are still correctly
// marked read-only. Each entry says why. "Read-only" here means "does not change
// the user's library or durable state they did not name" — producing the export
// or report the command exists to produce, at a path the user supplied, counts
// as read-only. Every entry carries mcp:writes-files=true, and no other
// read-only command does.
var readOnlyWriters = map[string]string{
	"newAnnotationsExportCmd": "writes the annotations export to the path the user passes",
	"newCollectionsBundleCmd": "writes the bundle directory the user passes",
	"newCollectionsExportCmd": "writes the collections export to the path the user passes",
	"newCreatorsAuditCmd":     "--orcid persists CrossRef ORCID evidence into the local creator_orcids sidecar table",
	"newDemoCmd":              "seeds its sandbox demo.db, and --reset deletes it",
	"newExportSnapshotCmd":    "writes the user's snapshot plus its own adjacent lock and checkpoint artifacts",
	"newImportDiscoverCmd":    "writes the discovery report to the path the user passes",
	"newImportMonitorCmd":     "writes the monitor manifest to the path the user passes",
	"newLibraryHealthCmd":     "writes the baseline and report to paths the user passes",
	"newLibraryWrappedCmd":    "writes the wrapped card to the path the user passes",

	// Known exception, not a settled one. `schema drift` writes
	// ~/.local/share/zotio/schema-baseline.json unconditionally on first run
	// (schema_drift.go, the !ok branch) and again under --update, to a default
	// path the user never names. It is mcp:hidden so it is not on the MCP tool
	// surface. It carries mcp:writes-files, so a `schema drift --update` step
	// inside `workflow run` preview gets --dry-run injected; whether that
	// command honours --dry-run for the baseline is the command's own
	// contract (decided standard 3: --dry-run performs no write of any kind).
	"newSchemaDriftCmd": "writes the schema baseline to a default path; a workflow preview injects --dry-run into it",
}

// readOnlyDispatchers reach write sinks only through the commands they build
// and run, which carry their own annotations. They write no file themselves,
// so they do not carry mcp:writes-files.
var readOnlyDispatchers = map[string]string{
	"newTailCmd": "builds and dispatches the command tree; the reachable sinks belong to the commands it runs, which carry their own annotations",
}

// clientMutators are the *client.Client methods that reach the dry-run gate.
var clientMutators = map[string]bool{
	"Post": true, "PostWithHeaders": true, "PostFormWithHeaders": true,
	"Put": true, "PutWithHeaders": true,
	"Patch": true, "PatchWithHeaders": true,
	"Delete": true, "DeleteWithHeaders": true,
}

var osWriters = map[string]bool{
	"WriteFile": true, "Create": true, "OpenFile": true, "Remove": true,
	"RemoveAll": true, "Rename": true, "MkdirAll": true, "Mkdir": true,
	"Truncate": true, "Chmod": true, "Symlink": true, "Link": true,
	"MkdirTemp": true, "CreateTemp": true,
}

// storeWriteSinks are store methods that write SQLite, matched on any
// receiver because callers hold the store in a local variable (db.ExecWrite).
var storeWriteSinks = map[string]bool{"ExecWrite": true}

var statefulPkgs = map[string]bool{
	"store": true, "journal": true, "config": true, "cache": true,
	"mutation": true, "vault": true, "state": true, "cliutil": true,
}

var writeVerbs = []string{
	"Write", "AtomicWrite", "Save", "Set", "Put", "Delete", "Remove", "Apply",
	"Insert", "Update", "Commit", "Append", "Record", "Persist", "Flush",
}

type cliPackage struct {
	fset  *token.FileSet
	files map[string]*ast.File
	funcs map[string]*ast.FuncDecl
	info  *types.Info
	// decls holds every function and method body, keyed by its object.
	decls map[types.Object]*ast.FuncDecl
}

// emptyImporter stands in for every import: only the package's own functions
// and methods are walked.
type emptyImporter map[string]*types.Package

func (m emptyImporter) Import(path string) (*types.Package, error) {
	if pkg := m[path]; pkg != nil {
		return pkg, nil
	}
	pkg := types.NewPackage(path, path[strings.LastIndex(path, "/")+1:])
	pkg.MarkComplete()
	m[path] = pkg
	return pkg, nil
}

type readOnlyCmd struct {
	ctor        string
	use         string
	file        string
	runs        []ast.Expr // every RunE/Run value the constructor sets
	writesFiles bool
}

type writeSink struct {
	fn   string
	file string
	line int
	kind string
	text string
}

func loadCLIPackage(t *testing.T) *cliPackage {
	t.Helper()
	p := &cliPackage{
		fset:  token.NewFileSet(),
		files: map[string]*ast.File{},
		funcs: map[string]*ast.FuncDecl{},
		info:  &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}},
		decls: map[types.Object]*ast.FuncDecl{},
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(p.fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		p.files[name] = f
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			p.funcs[fn.Name.Name] = fn
		}
	}
	files := make([]*ast.File, 0, len(p.files))
	for _, name := range slices.Sorted(maps.Keys(p.files)) {
		files = append(files, p.files[name])
	}
	// The stand-in imports make external references errors; they are expected.
	conf := types.Config{Importer: emptyImporter{}, Error: func(error) {}}
	_, _ = conf.Check("zotio/internal/cli", p.fset, files, p.info)
	for _, f := range files {
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				p.decls[p.info.Defs[fn.Name]] = fn
			}
		}
	}
	if len(p.funcs) < 500 {
		t.Fatalf("parsed only %d package functions; the walk is broken", len(p.funcs))
	}
	return p
}

// readOnlyCommands finds every cobra.Command literal annotated read-only.
// Annotations are not always inline: reading_list_state.go shares one through a
// helper, and a literal-only reader silently drops those commands.
func (p *cliPackage) readOnlyCommands() []readOnlyCmd {
	var out []readOnlyCmd
	for file, f := range p.files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || !isCobraCommandLit(lit) {
					return true
				}
				use, annos := p.commandFacts(lit)
				if annos["mcp:read-only"] != "true" {
					return true
				}
				out = append(out, readOnlyCmd{
					ctor:        fn.Name.Name,
					use:         use,
					file:        file,
					runs:        runEValues(fn, lit),
					writesFiles: annos["mcp:writes-files"] == "true",
				})
				return true
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ctor < out[j].ctor })
	return out
}

func isCobraCommandLit(lit *ast.CompositeLit) bool {
	sel, ok := lit.Type.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && x.Name == "cobra" && sel.Sel.Name == "Command"
}

func (p *cliPackage) commandFacts(lit *ast.CompositeLit) (use string, annos map[string]string) {
	annos = map[string]string{}
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		switch key.Name {
		case "Use":
			if v := basicString(kv.Value); v != "" {
				use = v
			}
		case "Annotations":
			for k, v := range p.annotationMap(kv.Value) {
				annos[k] = v
			}
		}
	}
	return use, annos
}

func (p *cliPackage) annotationMap(e ast.Expr) map[string]string {
	switch v := e.(type) {
	case *ast.CompositeLit:
		out := map[string]string{}
		for _, el := range v.Elts {
			kv, ok := el.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if k := basicString(kv.Key); k != "" {
				out[k] = basicString(kv.Value)
			}
		}
		return out
	case *ast.CallExpr:
		id, ok := v.Fun.(*ast.Ident)
		if !ok {
			return nil
		}
		fn := p.funcs[id.Name]
		if fn == nil || fn.Body == nil {
			return nil
		}
		var out map[string]string
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ret, ok := n.(*ast.ReturnStmt)
			if !ok || len(ret.Results) != 1 || out != nil {
				return true
			}
			if lit, ok := ret.Results[0].(*ast.CompositeLit); ok {
				out = p.annotationMap(lit)
			}
			return true
		})
		return out
	}
	return nil
}

func basicString(e ast.Expr) string {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return ""
	}
	return strings.Trim(lit.Value, "`\"")
}

// runEValues is the right entry point for reachability. A parent group's
// constructor calls its children's constructors, so entering at the constructor
// makes `journal` look like it reaches `journal undo`'s writes.
func runEValues(ctor *ast.FuncDecl, lit *ast.CompositeLit) []ast.Expr {
	isRun := func(name string) bool { return name == "RunE" || name == "Run" }
	var out []ast.Expr
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := kv.Key.(*ast.Ident); ok && isRun(key.Name) {
			out = append(out, kv.Value)
		}
	}
	ast.Inspect(ctor.Body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != len(assign.Rhs) {
			return true
		}
		for i, lhs := range assign.Lhs {
			if sel, ok := lhs.(*ast.SelectorExpr); ok && isRun(sel.Sel.Name) {
				out = append(out, assign.Rhs[i])
			}
		}
		return true
	})
	return out
}

// declOf resolves a reference to a function or concrete method of this package.
func (p *cliPackage) declOf(e ast.Expr) *ast.FuncDecl {
	switch v := e.(type) {
	case *ast.Ident:
		if fn, ok := p.info.Uses[v].(*types.Func); ok {
			return p.decls[fn.Origin()]
		}
	case *ast.SelectorExpr:
		return p.declOf(v.Sel)
	}
	return nil
}

// runBody resolves one RunE value: a literal, a named function or method, or a
// call to a factory, whose whole body is then walked. nil means unresolved.
func (p *cliPackage) runBody(e ast.Expr) *ast.BlockStmt {
	if lit, ok := e.(*ast.FuncLit); ok {
		return lit.Body
	}
	if call, ok := e.(*ast.CallExpr); ok {
		e = call.Fun
	}
	if fn := p.declOf(e); fn != nil {
		return fn.Body
	}
	return nil
}

// sinksFrom walks c's RunE values; unresolved holds the ones it cannot follow.
func (p *cliPackage) sinksFrom(c readOnlyCmd) (out []writeSink, unresolved []string) {
	seen := map[*ast.FuncDecl]bool{}
	var walk func(ast.Node)
	walk = func(n ast.Node) {
		ast.Inspect(n, func(x ast.Node) bool {
			id, ok := x.(*ast.Ident)
			if !ok {
				return true
			}
			fn := p.declOf(id)
			if fn == nil || seen[fn] {
				return true
			}
			seen[fn] = true
			out = append(out, p.markers(fn.Body, fn.Name.Name, p.fset.Position(fn.Pos()).Filename)...)
			walk(fn.Body)
			return true
		})
	}
	for _, run := range c.runs {
		body := p.runBody(run)
		if body == nil {
			unresolved = append(unresolved, fmt.Sprintf("%s:%d %s", c.file, p.fset.Position(run.Pos()).Line, types.ExprString(run)))
			continue
		}
		out = append(out, p.markers(body, c.ctor+" (RunE)", c.file)...)
		walk(body)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].file != out[j].file {
			return out[i].file < out[j].file
		}
		return out[i].line < out[j].line
	})
	return out, unresolved
}

func (p *cliPackage) markers(body ast.Node, fnName, file string) []writeSink {
	var out []writeSink
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		recv, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		line := p.fset.Position(call.Pos()).Line
		switch {
		case clientMutators[sel.Sel.Name]:
			out = append(out, writeSink{fnName, file, line, "HTTP", sel.Sel.Name})
		case recv.Name == "os" && osWriters[sel.Sel.Name]:
			out = append(out, writeSink{fnName, file, line, "LOCAL", "os." + sel.Sel.Name})
		case storeWriteSinks[sel.Sel.Name]:
			out = append(out, writeSink{fnName, file, line, "LOCAL", recv.Name + "." + sel.Sel.Name})
		case statefulPkgs[recv.Name] && hasWriteVerb(sel.Sel.Name):
			out = append(out, writeSink{fnName, file, line, "LOCAL", recv.Name + "." + sel.Sel.Name})
		}
		return true
	})
	return out
}

func hasWriteVerb(name string) bool {
	for _, v := range writeVerbs {
		if strings.HasPrefix(name, v) {
			return true
		}
	}
	return false
}

func TestReadOnlyCommandsReachNoWriteSink(t *testing.T) {
	p := loadCLIPackage(t)
	cmds := p.readOnlyCommands()
	if len(cmds) < 60 {
		t.Fatalf("found %d read-only commands, want the full set; annotation discovery is broken", len(cmds))
	}

	claimed := map[string]bool{}
	for _, c := range cmds {
		sinks, unresolved := p.sinksFrom(c)
		for _, u := range unresolved {
			t.Errorf("%s (%q) sets a RunE this walk cannot resolve, so its writes are unchecked: %s", c.ctor, c.use, u)
		}
		reason, writer := readOnlyWriters[c.ctor]
		dispatchReason, dispatcher := readOnlyDispatchers[c.ctor]
		if writer || dispatcher {
			claimed[c.ctor] = true
		}
		switch {
		case len(sinks) > 0 && !writer && !dispatcher:
			t.Errorf("%s (%q, %s) is annotated mcp:read-only=true but reaches %d write sink(s):\n%s\n"+
				"  A read-only command is exempt from --dry-run injection in workflow previews and is\n"+
				"  offered to MCP agents as safe. Either stop the write, drop the annotation, or add\n"+
				"  %s to readOnlyWriters with the reason it is legitimate and annotate it\n"+
				"  mcp:writes-files=true.",
				c.ctor, c.use, c.file, len(sinks), formatSinks(sinks), c.ctor)
		case len(sinks) == 0 && writer:
			t.Errorf("%s no longer reaches any write sink, so readOnlyWriters[%q] (%s) is stale; drop the entry",
				c.ctor, c.ctor, reason)
		case len(sinks) == 0 && dispatcher:
			t.Errorf("%s no longer reaches any write sink, so readOnlyDispatchers[%q] (%s) is stale; drop the entry",
				c.ctor, c.ctor, dispatchReason)
		}
		switch {
		case writer && !c.writesFiles:
			t.Errorf("%s (%q, %s) is in readOnlyWriters but lacks mcp:writes-files=true, so MCP advertises it\n"+
				"  readOnlyHint=true while it writes files; add the annotation", c.ctor, c.use, c.file)
		case !writer && c.writesFiles:
			t.Errorf("%s (%q, %s) is annotated mcp:writes-files=true but is not in readOnlyWriters; add it with\n"+
				"  the reason, or drop the annotation if it no longer writes files", c.ctor, c.use, c.file)
		}
	}

	for ctor := range readOnlyWriters {
		if !claimed[ctor] {
			t.Errorf("readOnlyWriters names %s, which is not a read-only command in this package", ctor)
		}
	}
	for ctor := range readOnlyDispatchers {
		if !claimed[ctor] {
			t.Errorf("readOnlyDispatchers names %s, which is not a read-only command in this package", ctor)
		}
	}
}

func formatSinks(sinks []writeSink) string {
	shown := sinks
	truncated := 0
	if len(shown) > 10 {
		truncated = len(shown) - 10
		shown = shown[:10]
	}
	var b strings.Builder
	for _, s := range shown {
		b.WriteString("    " + s.kind + " " + filepath.Base(s.file) + ":" +
			itoa(s.line) + "  " + s.text + "  (in " + s.fn + ")\n")
	}
	if truncated > 0 {
		b.WriteString("    … " + itoa(truncated) + " more\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}
