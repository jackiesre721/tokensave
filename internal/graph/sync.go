package graph

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tokensave/internal/store"
)

const maxFileBytes = 512 * 1024

var ignoreDirs = map[string]bool{
	".git": true, ".hg": true, ".svn": true, "node_modules": true, "vendor": true, "dist": true,
	"build": true, ".next": true, ".nuxt": true, "out": true, "target": true, "__pycache__": true,
	".venv": true, "venv": true, "env": true, ".idea": true, ".vscode": true, ".tokensave": true,
	"coverage": true, ".cache": true, ".turbo": true, ".parcel-cache": true, "bower_components": true,
	".pytest_cache": true, ".mypy_cache": true, ".ruff_cache": true, ".tox": true, "site-packages": true,
	"Pods": true, ".gradle": true, ".terraform": true, ".yarn": true, ".pnpm-store": true,
	"evals": true,
}

// SyncStats summarizes a Sync run.
type SyncStats struct {
	Project    string `json:"project"`
	Root       string `json:"root"`
	Files      int    `json:"files"`
	Indexed    int    `json:"indexed"`
	Unchanged  int    `json:"unchanged"`
	Removed    int    `json:"removed"`
	Skipped    int    `json:"skipped"`
	Nodes      int    `json:"nodes"`
	Edges      int    `json:"edges"`
	TotalNodes int    `json:"totalNodes"`
	TotalEdges int    `json:"totalEdges"`
	DurationMs int64  `json:"durationMs"`
}

// ParseFile dispatches to the language parser.
func ParseFile(relPath, src, lang string) *ParsedFile {
	switch lang {
	case "go":
		return ParseGo(relPath, src)
	case "typescript", "javascript":
		return ParseTSJS(relPath, src, lang)
	case "python":
		return ParsePython(relPath, src)
	}
	return nil
}

// Sync walks root, indexes new or changed source files and removes stale ones.
func Sync(st *store.Store, project, root string, full bool) (SyncStats, error) {
	t0 := time.Now()
	stats := SyncStats{Project: project, Root: root}
	root = filepath.Clean(root)
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return stats, err
	}

	existing := map[string]bool{}
	{
		rows, err := st.DB.Query(`SELECT path FROM gfiles WHERE project=?`, project)
		if err != nil {
			return stats, err
		}
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err == nil {
				existing[p] = true
			}
		}
		rows.Close()
	}

	type fileItem struct {
		rel, abs, lang string
		size           int64
		mtime          int64
	}
	var items []fileItem
	seen := map[string]bool{}
	walkErr := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if path != absRoot && (ignoreDirs[name] || strings.HasPrefix(name, ".") && name != "." && name != ".." && name != ".github" && name != ".claude" && name != ".agents") {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(absRoot, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		lang, ok := LanguageForPath(rel)
		if !ok {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.Size() > maxFileBytes {
			stats.Skipped++
			return nil
		}
		items = append(items, fileItem{rel: rel, abs: path, lang: lang, size: info.Size(), mtime: info.ModTime().Unix()})
		seen[rel] = true
		return nil
	})
	if walkErr != nil {
		return stats, walkErr
	}
	stats.Files = len(items)

	// Load existing file hashes.
	type fmeta struct {
		hash  string
		mtime int64
	}
	old := map[string]fmeta{}
	{
		rows, err := st.DB.Query(`SELECT path, COALESCE(hash,''), COALESCE(mtime,0) FROM gfiles WHERE project=?`, project)
		if err == nil {
			for rows.Next() {
				var p, h string
				var mt int64
				if err := rows.Scan(&p, &h, &mt); err == nil {
					old[p] = fmeta{h, mt}
				}
			}
			rows.Close()
		}
	}

	for _, it := range items {
		src, err := os.ReadFile(it.abs)
		if err != nil {
			stats.Skipped++
			continue
		}
		sum := sha1.Sum(src)
		hash := hex.EncodeToString(sum[:])
		if !full {
			if fm, ok := old[it.rel]; ok && fm.hash == hash {
				stats.Unchanged++
				continue
			}
		}
		pf := ParseFile(it.rel, string(src), it.lang)
		if pf == nil {
			continue
		}
		if err := replaceFile(st, project, it.rel, it.lang, hash, it.size, it.mtime, pf); err != nil {
			return stats, err
		}
		stats.Indexed++
		stats.Nodes += len(pf.Nodes)
		stats.Edges += len(pf.Edges)
	}

	// Remove files that no longer exist.
	for p := range existing {
		if !seen[p] {
			if err := removeFile(st, project, p); err == nil {
				stats.Removed++
			}
		}
	}

	if stats.Files == 0 {
		return stats, fmt.Errorf("no supported source files found under %s", absRoot)
	}
	st.DB.QueryRow(`SELECT COUNT(*) FROM gnodes WHERE project=?`, project).Scan(&stats.TotalNodes)
	st.DB.QueryRow(`SELECT COUNT(*) FROM gedges WHERE project=?`, project).Scan(&stats.TotalEdges)
	_, _ = st.DB.Exec(`INSERT INTO gmeta(project,key,value) VALUES(?,?,?) ON CONFLICT(project,key) DO UPDATE SET value=excluded.value`,
		project, "last_sync", time.Now().Format(time.RFC3339))
	stats.DurationMs = time.Since(t0).Milliseconds()
	return stats, nil
}

func removeFile(st *store.Store, project, rel string) error {
	st.Mu().Lock()
	defer st.Mu().Unlock()
	rows, err := st.DB.Query(`SELECT id FROM gnodes WHERE project=? AND file_path=?`, project, rel)
	var ids []string
	if err == nil {
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
	}
	for _, id := range ids {
		st.DB.Exec(`DELETE FROM gnodes_fts WHERE project=? AND id=?`, project, id)
	}
	st.DB.Exec(`DELETE FROM gnodes WHERE project=? AND file_path=?`, project, rel)
	st.DB.Exec(`DELETE FROM gedges WHERE project=? AND file_path=?`, project, rel)
	// Also drop edges pointing at nodes of this file via target ids (best effort).
	st.DB.Exec(`DELETE FROM gfiles WHERE project=? AND path=?`, project, rel)
	return nil
}

func replaceFile(st *store.Store, project, rel, lang, hash string, size int64, mtime int64, pf *ParsedFile) error {
	st.Mu().Lock()
	defer st.Mu().Unlock()
	tx, err := st.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// old node ids
	rows, err := tx.Query(`SELECT id FROM gnodes WHERE project=? AND file_path=?`, project, rel)
	var oldIDs []string
	if err == nil {
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				oldIDs = append(oldIDs, id)
			}
		}
		rows.Close()
	}
	for _, id := range oldIDs {
		if _, err := tx.Exec(`DELETE FROM gnodes_fts WHERE project=? AND id=?`, project, id); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM gnodes WHERE project=? AND file_path=?`, project, rel); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM gedges WHERE project=? AND file_path=?`, project, rel); err != nil {
		return err
	}
	for _, n := range pf.Nodes {
		exp := 0
		if n.IsExported {
			exp = 1
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO gnodes(project,id,kind,name,qualified_name,file_path,language,start_line,end_line,signature,docstring,is_exported)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			project, n.ID, n.Kind, n.Name, n.QualifiedName, n.FilePath, n.Language, n.StartLine, n.EndLine, n.Signature, n.Docstring, exp); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO gnodes_fts(id,project,name,qualified_name,signature,docstring) VALUES(?,?,?,?,?,?)`,
			n.ID, project, splitCamel(n.Name)+" "+n.Name, splitCamel(n.QualifiedName)+" "+n.QualifiedName, n.Signature, n.Docstring); err != nil {
			return err
		}
	}
	for _, e := range pf.Edges {
		if _, err := tx.Exec(`INSERT INTO gedges(project,source,target,kind,line,file_path,target_name) VALUES(?,?,?,?,?,?,?)`,
			project, e.Source, e.Target, e.Kind, e.Line, e.FilePath, e.TargetName); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO gfiles(project,path,hash,language,size,mtime,nodes,edges,indexed_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		project, rel, hash, lang, size, mtime, len(pf.Nodes), len(pf.Edges), time.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// splitCamel inserts spaces at camelCase boundaries so FTS matches sub-words.
func splitCamel(s string) string {
	var b strings.Builder
	var prev rune
	for i, r := range s {
		if i > 0 {
			if r >= 'A' && r <= 'Z' && (prev >= 'a' && prev <= 'z' || prev >= '0' && prev <= '9') {
				b.WriteByte(' ')
			} else if r == '_' || r == '.' || r == '/' || r == '-' {
				b.WriteByte(' ')
				prev = r
				continue
			}
		}
		b.WriteRune(r)
		prev = r
	}
	return b.String()
}

// EnsureIndexed indexes the project if it has never been synced.
func EnsureIndexed(st *store.Store, project, root string) (SyncStats, bool, error) {
	var n int
	st.DB.QueryRow(`SELECT COUNT(*) FROM gfiles WHERE project=?`, project).Scan(&n)
	if n > 0 {
		return SyncStats{Project: project, Root: root}, false, nil
	}
	s, err := Sync(st, project, root, false)
	return s, true, err
}

// ProjectDataRoot returns the absolute project root directory for project key.
func ResolveRoot(project, root string) string {
	if root != "" {
		if a, err := filepath.Abs(root); err == nil {
			return a
		}
		return root
	}
	return root
}
