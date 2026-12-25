package graph

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
)

var goBuiltins = map[string]bool{
	"len": true, "cap": true, "make": true, "new": true, "append": true, "copy": true,
	"delete": true, "panic": true, "recover": true, "print": true, "println": true,
	"string": true, "int": true, "int64": true, "int32": true, "uint": true, "uint64": true,
	"uint8": true, "byte": true, "rune": true, "float64": true, "float32": true, "bool": true,
	"error": true, "complex": true, "close": true, "min": true, "max": true, "clear": true,
	"any": true, "true": true, "false": true, "nil": true, "iota": true,
}

// ParseGo parses a Go source file with go/ast and extracts nodes and edges.
func ParseGo(path, src string) *ParsedFile {
	pf := &ParsedFile{Path: path, Language: "go"}
	lines := splitLinesKeep(src)
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		// keep whatever AST portions parsed when possible
		if f == nil {
			return pf
		}
	}
	pkg := f.Name.Name
	lineOf := func(p token.Pos) int { return fset.Position(p).Line }
	srcOf := func(from, to token.Pos) string {
		a, b := fset.Position(from).Offset, fset.Position(to).Offset
		if a < 0 || b > len(src) || a >= b {
			return ""
		}
		return src[a:b]
	}

	typeIDs := map[string]string{} // type name -> node id
	var pending []func(fileID string)

	addNode := func(n Node) string {
		pf.Nodes = append(pf.Nodes, n)
		return n.ID
	}
	seenCall := map[string]bool{}
	addCalls := func(fromID string, body ast.Node) {
		if body == nil {
			return
		}
		ast.Inspect(body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			name := calleeName(call.Fun)
			if name == "" || goBuiltins[name] {
				return true
			}
			ln := lineOf(call.Pos())
			k := fromID + "|" + name + "|" + strconv.Itoa(ln)
			if seenCall[k] {
				return true
			}
			seenCall[k] = true
			pf.Edges = append(pf.Edges, Edge{Source: fromID, Kind: EdgeCalls, Line: ln, FilePath: path, TargetName: name})
			return true
		})
	}
	_ = addNode
	_ = typeIDs
	_ = pending
	_ = addCalls

	// file-level imports (source is the file node; resolved by buildFileNode)
	for _, imp := range f.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		if p == "" {
			continue
		}
		pf.Edges = append(pf.Edges, Edge{Source: "", Kind: EdgeImports, Line: lineOf(imp.Pos()), FilePath: path, TargetName: p})
	}

	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			kind := KindFunction
			qn := pkg + "." + name
			recvType := ""
			if d.Recv != nil && len(d.Recv.List) > 0 {
				recvType = recvTypeName(d.Recv.List[0].Type)
				if recvType != "" {
					kind = KindMethod
					qn = pkg + "." + recvType + "." + name
				}
			}
			sigEnd := d.End()
			if d.Body != nil {
				sigEnd = d.Body.Lbrace
			}
			sig := strings.TrimSpace(srcOf(d.Pos(), sigEnd))
			sig = strings.Join(strings.Fields(sig), " ")
			if len(sig) > 240 {
				sig = sig[:240] + "…"
			}
			doc := ""
			if d.Doc != nil {
				doc = strings.TrimSpace(d.Doc.Text())
			}
			id := NodeID(path, kind, qn)
			addNode(Node{
				ID: id, Kind: kind, Name: name, QualifiedName: qn, FilePath: path, Language: "go",
				StartLine: lineOf(d.Pos()), EndLine: lineOf(d.End()), Signature: sig, Docstring: doc,
				IsExported: ast.IsExported(name),
			})
			if kind == KindMethod {
				if tid, ok := typeIDs[recvType]; ok {
					pf.Edges = append(pf.Edges, Edge{Source: tid, Target: id, Kind: EdgeContains, Line: lineOf(d.Pos()), FilePath: path, TargetName: name})
				}
			}
			addCalls(id, d.Body)

		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					name := s.Name.Name
					kind := KindTypeAlias
					switch t := s.Type.(type) {
					case *ast.StructType:
						kind = KindStruct
					case *ast.InterfaceType:
						kind = KindInterface
						_ = t
					}
					qn := pkg + "." + name
					id := NodeID(path, kind, qn)
					doc := ""
					if s.Doc != nil {
						doc = strings.TrimSpace(s.Doc.Text())
					} else if d.Doc != nil && len(d.Specs) == 1 {
						doc = strings.TrimSpace(d.Doc.Text())
					}
					sig := strings.TrimSpace(srcOf(s.Pos(), s.End()))
					if i := strings.IndexByte(sig, '{'); i > 0 {
						sig = strings.TrimSpace(sig[:i]) + " { ... }"
					}
					if len(sig) > 200 {
						sig = sig[:200] + "…"
					}
					typeIDs[name] = id
					addNode(Node{
						ID: id, Kind: kind, Name: name, QualifiedName: qn, FilePath: path, Language: "go",
						StartLine: lineOf(s.Pos()), EndLine: lineOf(s.End()), Signature: sig, Docstring: doc,
						IsExported: ast.IsExported(name),
					})
					// embedding / extends
					switch t := s.Type.(type) {
					case *ast.StructType:
						if t.Fields != nil {
							for _, fl := range t.Fields.List {
								if len(fl.Names) == 0 {
									if en := recvTypeName(fl.Type); en != "" {
										pf.Edges = append(pf.Edges, Edge{Source: id, Kind: EdgeExtends, Line: lineOf(fl.Pos()), FilePath: path, TargetName: en})
									}
								}
							}
						}
					case *ast.InterfaceType:
						if t.Methods != nil {
							for _, fl := range t.Methods.List {
								if len(fl.Names) == 0 {
									if en := recvTypeName(fl.Type); en != "" {
										pf.Edges = append(pf.Edges, Edge{Source: id, Kind: EdgeExtends, Line: lineOf(fl.Pos()), FilePath: path, TargetName: en})
									}
								}
							}
						}
					}
				case *ast.ValueSpec:
					kind := KindVariable
					if d.Tok == token.CONST {
						kind = KindConstant
					}
					for _, n := range s.Names {
						if n.Name == "_" {
							continue
						}
						qn := pkg + "." + n.Name
						id := NodeID(path, kind, qn)
						sig := strings.TrimSpace(srcOf(s.Pos(), s.End()))
						if len(sig) > 160 {
							sig = sig[:160] + "…"
						}
						doc := ""
						if s.Doc != nil {
							doc = strings.TrimSpace(s.Doc.Text())
						} else if s.Comment != nil {
							doc = strings.TrimSpace(s.Comment.Text())
						}
						addNode(Node{
							ID: id, Kind: kind, Name: n.Name, QualifiedName: qn, FilePath: path, Language: "go",
							StartLine: lineOf(s.Pos()), EndLine: lineOf(s.End()), Signature: sig, Docstring: doc,
							IsExported: ast.IsExported(n.Name),
						})
					}
				}
			}
		}
	}
	_ = lines
	buildFileNode(pf, len(lines), pkg)
	return pf
}

func calleeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	case *ast.IndexExpr:
		return calleeName(e.X)
	case *ast.IndexListExpr:
		return calleeName(e.X)
	case *ast.ParenExpr:
		return calleeName(e.X)
	case *ast.StarExpr:
		return calleeName(e.X)
	}
	return ""
}

func recvTypeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.StarExpr:
		return recvTypeName(e.X)
	case *ast.SelectorExpr:
		return e.Sel.Name
	case *ast.IndexExpr:
		return recvTypeName(e.X)
	case *ast.IndexListExpr:
		return recvTypeName(e.X)
	case *ast.ParenExpr:
		return recvTypeName(e.X)
	}
	return ""
}
