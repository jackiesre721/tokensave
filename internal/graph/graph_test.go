package graph

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tokensave/internal/store"
)

func testStore(t *testing.T) *store.Store {
	t.Helper()
	t.Setenv("TOKENSAVE_DATA_DIR", t.TempDir())
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

const sampleGo = `package demo

import "fmt"

// Greeter greets people.
type Greeter struct {
	Name string
}

// Greet prints a greeting.
func (g *Greeter) Greet() string {
	msg := g.assemble()
	fmt.Println(msg)
	return msg
}

func (g *Greeter) assemble() string {
	return "hello " + g.Name
}

func Run() {
	g := &Greeter{Name: "x"}
	g.Greet()
}
`

const sampleTS = `import { helper } from './util';

export interface Config { name: string }

// Widget does widget things.
export class Widget {
  constructor(name: string) {
    this.name = name;
  }
  render(): void {
    helper(this.name);
    console.log('widget');
  }
}

export function makeWidget(name: string) {
  const w = new Widget(name);
  w.render();
  return w;
}
`

const samplePY = `import os
from typing import List

# Item model.
class Item:
    def __init__(self, name):
        self.name = name

    def greet(self):
        return helper_fn(self.name)

def helper_fn(x):
    return "hi " + x

def main():
    it = Item("a")
    it.greet()
`

func TestSyncParseAndQuery(t *testing.T) {
	st := testStore(t)
	root := t.TempDir()
	writeFile(t, root, "demo.go", sampleGo)
	writeFile(t, root, "web/widget.ts", sampleTS)
	writeFile(t, root, "scripts/app.py", samplePY)
	writeFile(t, root, "README.md", "# readme\n")
	os.MkdirAll(filepath.Join(root, "node_modules", "x"), 0o755)
	writeFile(t, root, "node_modules/x/index.js", "function nope() {}\n")

	stats, err := Sync(st, "proj", root, true)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Files != 3 || stats.Nodes == 0 || stats.Edges == 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if gs := GetStatus(st, "proj", root); gs.Languages["go"] != 1 || gs.Languages["typescript"] != 1 || gs.Languages["python"] != 1 {
		t.Fatalf("languages: %+v", gs.Languages)
	}

	// incremental: nothing changed
	stats2, err := Sync(st, "proj", root, false)
	if err != nil {
		t.Fatal(err)
	}
	if stats2.Indexed != 0 || stats2.Unchanged != 3 {
		t.Fatalf("expected no changes, got %+v", stats2)
	}

	// incremental: modify go file
	writeFile(t, root, "demo.go", sampleGo+"\nfunc Extra() { Run() }\n")
	stats3, _ := Sync(st, "proj", root, false)
	if stats3.Indexed != 1 {
		t.Fatalf("expected 1 changed file, got %+v", stats3)
	}

	// search symbols
	nodes, err := SearchSymbols(st, "proj", "Greet", "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) == 0 || !strings.HasSuffix(nodes[0].QualifiedName, "Greet") {
		t.Fatalf("search Greet: %+v", nodes)
	}

	// callers/callees
	callers, err := Callers(st, "proj", "Greet", 10)
	if err != nil {
		t.Fatal(err)
	}
	foundRun := false
	for _, c := range callers {
		if strings.HasSuffix(c.Node.QualifiedName, "Run") {
			foundRun = true
		}
	}
	if !foundRun {
		t.Fatalf("expected Run to call Greet, got %+v", callers)
	}
	callees, err := Callees(st, "proj", "Run", 10)
	if err != nil {
		t.Fatal(err)
	}
	foundGreet := false
	for _, c := range callees {
		if strings.Contains(c.Node.QualifiedName, "Greet") {
			foundGreet = true
		}
	}
	if !foundGreet {
		t.Fatalf("expected Run to call Greet, got %+v", callees)
	}
	// TS cross-file import resolution: makeWidget -> Widget
	callees, _ = Callees(st, "proj", "makeWidget", 10)
	names := []string{}
	for _, c := range callees {
		names = append(names, c.Node.QualifiedName)
	}
	hasWidget := false
	for _, n := range names {
		if strings.HasSuffix(n, "Widget") || strings.HasSuffix(n, "render") || strings.HasSuffix(n, "helper") {
			hasWidget = true
		}
	}
	if !hasWidget {
		t.Fatalf("TS calls not resolved: %v", names)
	}
	// Python: main -> greet only (self call), not helper_fn
	callees, _ = Callees(st, "proj", "main", 10)
	for _, c := range callees {
		if strings.HasSuffix(c.Node.QualifiedName, "helper_fn") {
			t.Fatalf("python self call should not resolve to helper_fn: %+v", callees)
		}
	}

	// impact from assemble should include Greet and Run
	imp, err := Impact(st, "proj", "assemble", 3)
	if err != nil {
		t.Fatal(err)
	}
	txt := ""
	for _, it := range imp {
		txt += it.Node.QualifiedName + " "
	}
	if !strings.Contains(txt, "Greet") || !strings.Contains(txt, "Run") {
		t.Fatalf("impact incomplete: %v", txt)
	}

	// empty directory
	empty := t.TempDir()
	if _, err := Sync(st, "empty", empty, true); err == nil {
		t.Fatal("expected error syncing empty dir")
	}

	// files + status
	files, _ := Files(st, "proj", 10)
	if len(files) != 3 {
		t.Fatalf("files=%+v", files)
	}
	if fs := GetStatus(st, "proj", root); fs.Files != 3 {
		t.Fatalf("status=%+v", fs)
	}
}

func TestExplore(t *testing.T) {
	st := testStore(t)
	root := t.TempDir()
	writeFile(t, root, "demo.go", sampleGo)
	writeFile(t, root, "web/widget.ts", sampleTS)
	writeFile(t, root, "scripts/app.py", samplePY)
	if _, err := Sync(st, "proj", root, true); err != nil {
		t.Fatal(err)
	}
	res, err := Explore(st, "proj", root, "Greet greeting", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) == 0 || !strings.Contains(res.Output, "demo.go") {
		t.Fatalf("explore missed demo.go:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "### ") || !strings.Contains(res.Output, "```go") {
		t.Fatalf("missing headers/fences:\n%s", res.Output)
	}
	if len(res.Output) > 20000 {
		t.Fatalf("explore output too big: %d", len(res.Output))
	}
	// node
	nr, err := GetNode(st, "proj", root, "Widget", true)
	if err != nil {
		t.Fatal(err)
	}
	if nr.ID == "" || !strings.Contains(nr.Code, "class Widget") {
		t.Fatalf("node code missing: %+v", nr)
	}
}
