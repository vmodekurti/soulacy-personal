// api_skills.go — REST API handlers for skills, registry installs and provisioning.
// Split from api.go; behavior unchanged.
package gateway

import (
	"context"
	"fmt"
	builtinskills "github.com/soulacy/soulacy/internal/skills/builtin"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"

	"github.com/soulacy/soulacy/internal/config"
	"github.com/soulacy/soulacy/internal/introspect"
	"github.com/soulacy/soulacy/internal/pkgregistry"
	"github.com/soulacy/soulacy/internal/plugininstall"
	"github.com/soulacy/soulacy/pkg/plugin"
)

// handleListSkills returns the catalog of all loaded Agent Skills.
func (s *Server) handleListSkills(c *fiber.Ctx) error {
	if s.skillLoader == nil {
		return c.JSON(fiber.Map{"skills": []struct{}{}, "count": 0})
	}
	all := s.skillLoader.All()

	type skillSummary struct {
		Name          string            `json:"name"`
		Description   string            `json:"description"`
		License       string            `json:"license,omitempty"`
		Compatibility string            `json:"compatibility,omitempty"`
		Metadata      map[string]string `json:"metadata,omitempty"`
		Dir           string            `json:"dir"`
		Resources     []string          `json:"resources"`
		// Builtin marks a skill seeded from Soulacy's own catalog (editable;
		// an edited copy is never overwritten by upgrades).
		Builtin bool `json:"builtin"`
	}
	out := make([]skillSummary, len(all))
	for i, sk := range all {
		out[i] = skillSummary{
			Name:          sk.Name,
			Description:   sk.Description,
			License:       sk.License,
			Compatibility: sk.Compatibility,
			Metadata:      sk.Metadata,
			Dir:           sk.Dir,
			Resources:     sk.ResourceFiles(),
			Builtin:       builtinskills.IsBuiltin(sk.Dir),
		}
	}
	return c.JSON(fiber.Map{"skills": out, "count": len(out)})
}

// handleGetSkill returns the full content (instructions) of a single skill.
func (s *Server) handleGetSkill(c *fiber.Ctx) error {
	if s.skillLoader == nil {
		return s.errMsg(c, fiber.StatusNotFound, "skills not enabled")
	}
	name := c.Params("name")
	sk := s.skillLoader.Get(name)
	if sk == nil {
		return s.errMsg(c, fiber.StatusNotFound, "skill not found")
	}
	return c.JSON(fiber.Map{
		"name":          sk.Name,
		"description":   sk.Description,
		"license":       sk.License,
		"compatibility": sk.Compatibility,
		"metadata":      sk.Metadata,
		"allowed_tools": sk.AllowedTools,
		"body":          sk.Body,
		"dir":           sk.Dir,
		"resources":     sk.ResourceFiles(),
	})
}

// handleProvisionAgenticSkill fetches a skill from agenticskills.io and
// installs it into ~/.soulacy/skills/ — no restart required.
//
// Request:  POST /api/skills/provision-agenticskills
//
//	Body:   { "url": "https://agenticskills.io/skills/frontend-design" }
//	        or { "slug": "frontend-design" }
//
// Response (success): { "ok": true, "slug": "...", "source": "org/repo@sha", "message": "..." }
// Response (error):   { "ok": false, "error": "..." }
//
// Flow:
//  1. Derive slug from the URL or the slug field.
//  2. Fetch the agenticskills.io skill page HTML.
//  3. Extract the "View on GitHub" blob URL via regex.
//  4. Download the raw SKILL.md from raw.githubusercontent.com.
//  5. Write to ~/.soulacy/skills/<slug>/SKILL.md.
//  6. Hot-rescan via the Scan() method on the loader (if available).
var githubBlobRe = regexp.MustCompile(`href="(https://github\.com/[^/]+/[^/]+/blob/[^/"]+/[^"]+/SKILL\.md)"`)

// handleRescanSkills re-scans the skill directories so freshly installed
// skills (e.g. `sy skill install <slug>`, Story E18) hot-load without a
// gateway restart.
//
// POST /api/v1/skills/rescan → { "ok": true, "count": <loaded skills> }
func (s *Server) handleRescanSkills(c *fiber.Ctx) error {
	if s.skillLoader == nil {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{
			"ok": false, "error": "skill loader unavailable",
		})
	}
	scanner, ok := s.skillLoader.(interface{ Scan() []error })
	if !ok {
		return c.Status(fiber.StatusNotImplemented).JSON(fiber.Map{
			"ok": false, "error": "skill loader does not support rescanning",
		})
	}
	if errs := scanner.Scan(); len(errs) > 0 {
		msgs := make([]string, len(errs))
		for i, e := range errs {
			msgs[i] = e.Error()
		}
		return c.JSON(fiber.Map{"ok": true, "count": len(s.skillLoader.All()), "warnings": msgs})
	}
	return c.JSON(fiber.Map{"ok": true, "count": len(s.skillLoader.All())})
}

func (s *Server) handleInstallRegistrySkill(c *fiber.Ctx) error {
	if s.skillLoader == nil {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{
			"ok": false, "error": "skill loader unavailable",
		})
	}
	var body struct {
		Slug            string `json:"slug"`
		AllowUnverified bool   `json:"allow_unverified"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"ok": false, "error": "invalid JSON body"})
	}
	slug := strings.TrimSpace(body.Slug)
	if slug == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"ok": false, "error": "slug is required"})
	}

	ctx, cancel := context.WithTimeout(c.UserContext(), 90*time.Second)
	defer cancel()
	eng, warnings := pkgregistry.FromConfig(s.configuredOrDefaultRegistries(), s.log)
	pkg, err := eng.Resolve(ctx, slug)
	if err != nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"ok":       false,
			"error":    err.Error(),
			"warnings": registryWarningStrings(warnings),
		})
	}

	verified := pkg.Signature != "" && eng.VerifiesSignatures(pkg.Provider)
	if !verified && !body.AllowUnverified {
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{
			"ok":       false,
			"error":    "authenticity cannot be verified for this package",
			"code":     "unverified_package",
			"slug":     pkg.Slug,
			"provider": pkg.Provider,
			"remedy":   "Enable \"Allow unverified install\" only if you trust the source, or configure signing_key for the registry.",
		})
	}

	wsPaths, err := config.ResolveWorkspace()
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"ok": false, "error": "cannot resolve workspace: " + err.Error()})
	}
	if err := os.MkdirAll(wsPaths.Skills, 0o755); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"ok": false, "error": "create skills dir: " + err.Error()})
	}
	staging := filepath.Join(wsPaths.Skills, fmt.Sprintf(".staging-%d", time.Now().UnixNano()))
	if err := eng.Fetch(ctx, pkg, staging); err != nil {
		_ = os.RemoveAll(staging)
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{"ok": false, "error": "fetch failed: " + err.Error()})
	}
	cleanup := func() { _ = os.RemoveAll(staging) }
	candidates, err := registrySkillCandidates(staging)
	if err != nil {
		cleanup()
		return c.Status(fiber.StatusUnprocessableEntity).JSON(fiber.Map{
			"ok": false, "error": fmt.Sprintf("package %q has no SKILL.md at its root or in a conventional skills/ directory", pkg.Slug),
		})
	}

	pipeline := introspect.Pipeline{DryRun: &introspect.DryRunConfig{Timeout: 5 * time.Second}}
	type preparedSkill struct {
		name   string
		source string
		dest   string
		report introspect.SecurityReport
	}
	prepared := make([]preparedSkill, 0, len(candidates))
	alreadyInstalled := make([]string, 0)
	for _, source := range candidates {
		name := registrySkillDirName(pkg.Slug)
		if len(candidates) > 1 {
			name = filepath.Base(source)
		}
		dest := filepath.Join(wsPaths.Skills, name)
		if _, statErr := os.Stat(dest); statErr == nil {
			alreadyInstalled = append(alreadyInstalled, name)
			continue
		}
		var manifest *plugin.Manifest
		if m, manifestErr := plugininstall.ReadManifest(source); manifestErr == nil {
			manifest = &m
		}
		report := pipeline.Run(ctx, source, manifest)
		if report.Verdict == introspect.VerdictDanger {
			cleanup()
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{
				"ok":              false,
				"error":           fmt.Sprintf("skill %q failed safety introspection", name),
				"code":            "danger_verdict",
				"security_report": report,
			})
		}
		prepared = append(prepared, preparedSkill{name: name, source: source, dest: dest, report: report})
	}
	if len(prepared) == 0 {
		cleanup()
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{
			"ok": false, "error": "all skills in this package are already installed", "code": "already_installed",
		})
	}
	installed := make([]string, 0, len(prepared))
	for _, skill := range prepared {
		if renameErr := os.Rename(skill.source, skill.dest); renameErr != nil {
			for _, name := range installed {
				_ = os.RemoveAll(filepath.Join(wsPaths.Skills, name))
			}
			cleanup()
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"ok": false, "error": "activate skill: " + renameErr.Error()})
		}
		installed = append(installed, skill.name)
	}
	cleanup()

	rescanWarnings := []string{}
	if scanner, ok := s.skillLoader.(interface{ Scan() []error }); ok {
		for _, e := range scanner.Scan() {
			if e != nil {
				rescanWarnings = append(rescanWarnings, e.Error())
			}
		}
	}
	if len(alreadyInstalled) > 0 {
		rescanWarnings = append(rescanWarnings, fmt.Sprintf("Skipped already-installed skills: %s", strings.Join(alreadyInstalled, ", ")))
	}
	s.log.Info("skill package installed from registry via API",
		zap.String("slug", pkg.Slug), zap.String("provider", pkg.Provider), zap.Strings("skills", installed), zap.Bool("verified", verified))
	message := fmt.Sprintf("Installed and hot-loaded %d skills.", len(installed))
	if len(installed) == 1 {
		message = fmt.Sprintf("Skill %q installed and hot-loaded.", installed[0])
	}
	reports := make([]introspect.SecurityReport, 0, len(prepared))
	paths := make([]string, 0, len(prepared))
	for _, skill := range prepared {
		reports = append(reports, skill.report)
		paths = append(paths, skill.dest)
	}
	return c.JSON(fiber.Map{
		"ok":               true,
		"slug":             pkg.Slug,
		"name":             installed[0],
		"names":            installed,
		"path":             paths[0],
		"paths":            paths,
		"version":          pkg.Version,
		"provider":         pkg.Provider,
		"verified":         verified,
		"security_report":  reports[0],
		"security_reports": reports,
		"warnings":         append(registryWarningStrings(warnings), rescanWarnings...),
		"message":          message,
	})
}

// registrySkillCandidates accepts a single skill at the package root or a
// conventional collection whose immediate skills/* children contain SKILL.md.
func registrySkillCandidates(root string) ([]string, error) {
	if info, err := os.Stat(filepath.Join(root, "SKILL.md")); err == nil && !info.IsDir() {
		return []string{root}, nil
	}
	entries, err := os.ReadDir(filepath.Join(root, "skills"))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		dir := filepath.Join(root, "skills", entry.Name())
		if info, statErr := os.Stat(filepath.Join(dir, "SKILL.md")); statErr == nil && !info.IsDir() {
			out = append(out, dir)
		}
	}
	if len(out) == 0 {
		return nil, os.ErrNotExist
	}
	return out, nil
}

func registryWarningStrings(warnings []error) []string {
	out := make([]string, 0, len(warnings))
	for _, w := range warnings {
		if w != nil {
			out = append(out, w.Error())
		}
	}
	return out
}

func registrySkillDirName(slug string) string {
	name := path.Base(strings.TrimSuffix(strings.TrimSuffix(slug, "/"), ".git"))
	name = strings.TrimSuffix(name, ".git")
	if name == "" || name == "." || name == "/" {
		return "skill"
	}
	return name
}

func (s *Server) handleProvisionAgenticSkill(c *fiber.Ctx) error {
	if s.skillLoader == nil {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{
			"ok": false, "error": "skill loader not initialised",
		})
	}

	var body struct {
		URL  string `json:"url"`
		Slug string `json:"slug"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"ok": false, "error": "invalid JSON body"})
	}

	// Derive slug.
	slug := strings.TrimSpace(body.Slug)
	if slug == "" && body.URL != "" {
		u, err := url.Parse(strings.TrimSpace(body.URL))
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"ok": false, "error": "invalid URL"})
		}
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) < 2 || parts[0] != "skills" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
				"ok": false, "error": "URL must be https://agenticskills.io/skills/<slug>",
			})
		}
		slug = parts[1]
	}
	if slug == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"ok": false, "error": "url or slug required"})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client := &http.Client{Timeout: 30 * time.Second}

	// 1. Fetch agenticskills.io page.
	pageURL := fmt.Sprintf("https://agenticskills.io/skills/%s", url.PathEscape(slug))
	pageReq, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"ok": false, "error": err.Error()})
	}
	pageReq.Header.Set("User-Agent", "Soulacy/1.0 (+https://github.com/soulacy/soulacy)")

	pageResp, err := client.Do(pageReq)
	if err != nil {
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{
			"ok": false, "error": fmt.Sprintf("agenticskills.io unreachable: %v", err),
		})
	}
	defer pageResp.Body.Close()

	if pageResp.StatusCode == http.StatusNotFound {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"ok": false, "error": fmt.Sprintf("skill %q not found on agenticskills.io", slug),
		})
	}
	if pageResp.StatusCode >= 300 {
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{
			"ok": false, "error": fmt.Sprintf("agenticskills.io: HTTP %d", pageResp.StatusCode),
		})
	}

	pageHTML, err := io.ReadAll(io.LimitReader(pageResp.Body, 2<<20)) // 2 MB cap
	if err != nil {
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{"ok": false, "error": "failed to read page"})
	}

	// 2. Extract GitHub blob URL from page.
	match := githubBlobRe.FindSubmatch(pageHTML)
	if match == nil {
		return c.Status(fiber.StatusUnprocessableEntity).JSON(fiber.Map{
			"ok":    false,
			"error": "could not find SKILL.md GitHub source on agenticskills.io — the skill may not have a public GitHub source",
		})
	}
	blobURL := string(match[1])

	// 3. Convert blob URL → raw URL.
	// https://github.com/{org}/{repo}/blob/{ref}/{path}
	// → https://raw.githubusercontent.com/{org}/{repo}/{ref}/{path}
	rawURL := strings.Replace(blobURL, "https://github.com/", "https://raw.githubusercontent.com/", 1)
	rawURL = strings.Replace(rawURL, "/blob/", "/", 1)

	rawReq, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"ok": false, "error": err.Error()})
	}
	rawResp, err := client.Do(rawReq)
	if err != nil {
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{
			"ok": false, "error": fmt.Sprintf("download SKILL.md: %v", err),
		})
	}
	defer rawResp.Body.Close()

	if rawResp.StatusCode >= 300 {
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{
			"ok": false, "error": fmt.Sprintf("GitHub: HTTP %d for SKILL.md", rawResp.StatusCode),
		})
	}

	skillMD, err := io.ReadAll(io.LimitReader(rawResp.Body, 1<<20)) // 1 MB cap
	if err != nil {
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{"ok": false, "error": "failed to read SKILL.md"})
	}

	// 4. Write to <workspace>/skills/<slug>/SKILL.md.
	wsPaths, err := config.ResolveWorkspace()
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"ok": false, "error": "cannot resolve workspace",
		})
	}
	skillDir := filepath.Join(wsPaths.Skills, slug)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"ok": false, "error": fmt.Sprintf("create skill dir: %v", err),
		})
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), skillMD, 0o644); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"ok": false, "error": fmt.Sprintf("write SKILL.md: %v", err),
		})
	}

	// 5. Hot-rescan (skills.Loader implements Scan(); use type assertion to
	//    avoid adding the method to the runtime.SkillLoader interface).
	if scanner, ok := s.skillLoader.(interface{ Scan() []error }); ok {
		_ = scanner.Scan()
	}

	// Derive a friendly source label from the blob URL.
	// e.g. "anthropics/skills@5be498e"
	source := strings.TrimPrefix(blobURL, "https://github.com/")
	if i := strings.Index(source, "/blob/"); i >= 0 {
		repo := source[:i]
		rest := source[i+len("/blob/"):]
		sha := rest
		if j := strings.Index(rest, "/"); j >= 0 {
			sha = rest[:j]
		}
		if len(sha) > 8 {
			sha = sha[:8]
		}
		source = repo + "@" + sha
	}

	return c.JSON(fiber.Map{
		"ok":      true,
		"slug":    slug,
		"source":  source,
		"message": fmt.Sprintf("Skill %q installed from %s.", slug, source),
	})
}

// --- Templates ---
//
// Starter agent definitions a user can clone with one click. Inspired by
// Langflow's "New Project from Template" flow. Default templates ship
// embedded in the binary; users can drop additional *.yaml files under
// ~/.soulacy/templates to extend or override.
