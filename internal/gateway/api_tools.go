// api_tools.go — REST API handlers for the tool catalog and Python tool discovery.
// Split from api.go; behavior unchanged.
package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/soulacy/soulacy/internal/config"
	"github.com/soulacy/soulacy/internal/policy"
)

// handleToolCatalog returns every tool an agent could be wired to:
//   - python_tools: every *.py in ~/.soulacy/tools/ (the convention) and in
//     <agent_dir>/tools/ for each configured agent dir.
//   - mcp_tools:    every tool exposed by a currently-connected MCP server,
//     with the full namespaced name (mcp__<server>__<tool>).
//   - builtins:     Go-native tools shipped with the engine (web_search,
//     read_skill, etc.).
//
// Used by the Agents Edit page's python_file picker and by the Builder so the
// LLM picks real tools instead of inventing names.
//
// PRODUCTION_AUDIT → HIGH/Caching: this used to do dozens of stat/open/read
// syscalls per request (GUI polls, Builder calls every turn). Now wrapped in
// a 30s TTL cache + extractPythonDocstring memoises on (path, mtime). The
// file watcher additionally calls InvalidateToolCatalog() when it sees a
// *.py change so freshly-added tools surface immediately instead of waiting
// up to 30s. MCP tools refresh on every call because the MCP client tracks
// connection state separately and we want that to be live.
func (s *Server) handleToolCatalog(c *fiber.Ctx) error {
	catalog := s.toolCatalog()
	return c.JSON(catalog)
}

// toolCatalogPayload is the shape returned by /tool-catalog. Defined as a
// named type so we can cache fully-rendered responses without re-marshalling.
type toolCatalogPayload struct {
	PythonTools []pyToolView      `json:"python_tools"`
	MCPTools    []mcpToolView     `json:"mcp_tools"`
	Builtins    []builtinToolView `json:"builtins"`
}
type pyToolView struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Description string `json:"description"`
}
type mcpToolView struct {
	FullName    string `json:"full_name"`
	Name        string `json:"name"`
	Server      string `json:"server"`
	Description string `json:"description"`
	// Params is a compact hint of the tool's argument names (required marked
	// with *), e.g. "title*:string, description:string" — so a caller (notably
	// the Studio compiler) passes the RIGHT keyword arguments instead of guessing.
	Params string `json:"params,omitempty"`
	// Risk is the 5-tier risk classification for this MCP tool.
	Risk string `json:"risk,omitempty"`
}
type builtinToolView struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Risk is the 5-tier risk classification (safe/write/network/privileged/
	// shell_system) so the UI can show a tool's blast radius before an agent is
	// bound to a channel.
	Risk string `json:"risk,omitempty"`
}

const toolCatalogTTL = 30 * time.Second

// toolCatalog returns a fresh-enough catalog. The Python-tools portion is
// memoised behind a TTL; MCP and built-ins are recomputed because they're
// cheap (in-memory snapshots) and we want them live.
func (s *Server) toolCatalog() toolCatalogPayload {
	// Hot-path: serve the cached Python list if still fresh.
	s.toolCatalogMu.Lock()
	cached := s.toolCatalogCache
	cachedAt := s.toolCatalogAt
	s.toolCatalogMu.Unlock()

	var pys []pyToolView
	if cached != nil && time.Since(cachedAt) < toolCatalogTTL {
		pys = cached
	} else {
		pys = s.scanPythonTools()
		s.toolCatalogMu.Lock()
		s.toolCatalogCache = pys
		s.toolCatalogAt = time.Now()
		s.toolCatalogMu.Unlock()
	}

	mcps := s.snapshotMCPTools()
	builtins := s.snapshotBuiltins()
	return toolCatalogPayload{PythonTools: pys, MCPTools: mcps, Builtins: builtins}
}

// InvalidateToolCatalog drops the cache so the next call rescans. Called by
// the file watcher when it sees a *.py change under any tool dir.
func (s *Server) InvalidateToolCatalog() {
	s.toolCatalogMu.Lock()
	s.toolCatalogCache = nil
	s.toolCatalogMu.Unlock()
}

// PythonToolDirs returns the on-disk directories the catalog watches for
// .py files. Used by the file watcher to know which paths to monitor.
func (s *Server) PythonToolDirs() []string {
	var dirs []string
	if home, err := os.UserHomeDir(); err == nil {
		if wsPaths, werr := config.ResolveWorkspace(); werr == nil {
			dirs = append(dirs, wsPaths.Tools)
		} else {
			dirs = append(dirs, filepath.Join(home, ".soulacy", "tools"))
		}
	}
	for _, ad := range s.cfg.AgentDirs {
		dirs = append(dirs, filepath.Join(ad, "tools"))
	}
	return dirs
}

func (s *Server) scanPythonTools() []pyToolView {
	var pys []pyToolView
	seen := map[string]bool{}
	scanDir := func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".py") {
				continue
			}
			full := filepath.Join(dir, e.Name())
			if seen[full] {
				continue
			}
			seen[full] = true
			name := strings.TrimSuffix(e.Name(), ".py")
			pys = append(pys, pyToolView{
				Name: name, Path: full,
				Description: extractPythonDocstring(full),
			})
		}
	}
	for _, d := range s.PythonToolDirs() {
		scanDir(d)
	}
	return pys
}

func (s *Server) snapshotMCPTools() []mcpToolView {
	var mcps []mcpToolView
	if s.mcp == nil {
		return mcps
	}
	for _, srv := range s.mcp.ServersSnapshot() {
		if !srv.Connected {
			continue
		}
		for _, t := range srv.Tools {
			mcps = append(mcps, mcpToolView{
				FullName: t.FullName, Name: t.Name,
				Server: srv.ID, Description: t.Description,
				Params: t.Params,
				Risk:   policy.RiskTierOf(t.FullName).String(),
			})
		}
	}
	return mcps
}

func (s *Server) snapshotBuiltins() []builtinToolView {
	var builtins []builtinToolView
	if s.engine == nil {
		return builtins
	}
	for _, b := range s.engine.Builtins() {
		builtins = append(builtins, builtinToolView{
			Name: b.Name, Description: b.Description,
			Risk: policy.RiskTierOf(b.Name).String(),
		})
	}
	return builtins
}

// docstringCache memoises extractPythonDocstring results by (path, mtime).
// PRODUCTION_AUDIT → LOW/Performance: was an 8KB read + regex per file per
// Builder turn. Now O(1) for unchanged files.
var (
	docstringMu    sync.RWMutex
	docstringCache = map[string]docstringEntry{}
)

type docstringEntry struct {
	mtime time.Time
	doc   string
}

// extractPythonDocstring reads the first triple-quoted docstring out of a
// Python file (capped at the first 8KB). Cached by (path, mtime).
func extractPythonDocstring(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	mtime := info.ModTime()

	docstringMu.RLock()
	hit, ok := docstringCache[path]
	docstringMu.RUnlock()
	if ok && hit.mtime.Equal(mtime) {
		return hit.doc
	}

	doc := extractPythonDocstringUncached(path)
	docstringMu.Lock()
	docstringCache[path] = docstringEntry{mtime: mtime, doc: doc}
	docstringMu.Unlock()
	return doc
}

func extractPythonDocstringUncached(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, 8192)
	n, _ := f.Read(buf)
	src := string(buf[:n])
	// Look for the first """ or ''' after optional shebang/imports.
	for _, q := range []string{`"""`, `'''`} {
		start := strings.Index(src, q)
		if start < 0 {
			continue
		}
		rest := src[start+3:]
		end := strings.Index(rest, q)
		if end < 0 {
			continue
		}
		doc := strings.TrimSpace(rest[:end])
		// Keep just the first paragraph — short and useful for tooltips.
		if i := strings.Index(doc, "\n\n"); i >= 0 {
			doc = doc[:i]
		}
		// Single-line collapse
		doc = strings.ReplaceAll(doc, "\n", " ")
		if len(doc) > 240 {
			doc = doc[:240] + "…"
		}
		return doc
	}
	return ""
}
