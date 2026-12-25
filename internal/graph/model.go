// Package graph builds and queries a lightweight code graph (files, symbols,
// calls/imports/extends edges) stored in the shared SQLite database.
package graph

import (
	"crypto/sha1"
	"encoding/hex"
	"path/filepath"
	"strings"
)

// Node kinds.
const (
	KindFile      = "file"
	KindClass     = "class"
	KindStruct    = "struct"
	KindInterface = "interface"
	KindEnum      = "enum"
	KindTypeAlias = "type_alias"
	KindFunction  = "function"
	KindMethod    = "method"
	KindVariable  = "variable"
	KindConstant  = "constant"
	KindField     = "field"
)

// Edge kinds.
const (
	EdgeContains   = "contains"
	EdgeCalls      = "calls"
	EdgeImports    = "imports"
	EdgeExtends    = "extends"
	EdgeImplements = "implements"
	EdgeReferences = "references"
)

// Node is a code symbol.
type Node struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	Name          string `json:"name"`
	QualifiedName string `json:"qualifiedName"`
	FilePath      string `json:"filePath"`
	Language      string `json:"language"`
	StartLine     int    `json:"startLine"`
	EndLine       int    `json:"endLine"`
	Signature     string `json:"signature,omitempty"`
	Docstring     string `json:"docstring,omitempty"`
	IsExported    bool   `json:"isExported,omitempty"`
}

// Edge is a directed relationship. Target may be empty for unresolved
// references; TargetName always carries the referenced symbol name.
type Edge struct {
	Source     string `json:"source,omitempty"`
	Target     string `json:"target,omitempty"`
	Kind       string `json:"kind"`
	Line       int    `json:"line,omitempty"`
	FilePath   string `json:"filePath,omitempty"`
	TargetName string `json:"targetName,omitempty"`
}

// ParsedFile is the result of parsing one source file.
type ParsedFile struct {
	Path     string
	Language string
	Nodes    []Node
	Edges    []Edge
}

// NodeID derives a stable id from file path, kind and qualified name.
func NodeID(projectIndependentPath, kind, qualified string) string {
	sum := sha1.Sum([]byte(projectIndependentPath + "|" + kind + "|" + qualified))
	return hex.EncodeToString(sum[:])[:12]
}

// LanguageForPath returns the language name and whether the extension is
// supported.
func LanguageForPath(path string) (string, bool) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go":
		return "go", true
	case ".ts", ".tsx", ".mts", ".cts":
		return "typescript", true
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript", true
	case ".py", ".pyi":
		return "python", true
	}
	return "", false
}

// buildFileNode creates the file-level node and contains edges for a parse result.
func buildFileNode(pf *ParsedFile, lines int, pkgName string) {
	name := filepath.Base(pf.Path)
	qn := pf.Path
	if pkgName != "" {
		qn = pkgName + "." + name
	}
	fn := Node{
		ID:            NodeID(pf.Path, KindFile, qn),
		Kind:          KindFile,
		Name:          name,
		QualifiedName: qn,
		FilePath:      pf.Path,
		Language:      pf.Language,
		StartLine:     1,
		EndLine:       lines,
	}
	pf.Nodes = append([]Node{fn}, pf.Nodes...)
	var edges []Edge
	for _, n := range pf.Nodes[1:] {
		edges = append(edges, Edge{Source: fn.ID, Target: n.ID, Kind: EdgeContains, Line: n.StartLine, FilePath: pf.Path, TargetName: n.Name})
	}
	// append contains edges at the front so they precede semantic edges
	for i := range pf.Edges {
		if pf.Edges[i].Source == "" {
			pf.Edges[i].Source = fn.ID
		}
	}
	pf.Edges = append(edges, pf.Edges...)
}

// lineIndex helper: line number (1-based) to string.
func splitLinesKeep(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Split(s, "\n")
}
