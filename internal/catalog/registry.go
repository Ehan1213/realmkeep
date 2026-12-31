package catalog

import (
	"bytes"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/template"

	catalogassets "github.com/Ehan1213/realmkeep/catalog"
	"github.com/Ehan1213/realmkeep/internal/core"
	"gopkg.in/yaml.v3"
)

var (
	validSlugRe         = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	validEnvKeyRe       = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	validPinnedDigestRe = regexp.MustCompile(`^[^\s@]+@sha256:[0-9a-fA-F]+$`)
)

// EnvPair represents a sorted key-value environment entry passed to Compose templates.
type EnvPair struct {
	Key   string
	Value string
}

type composeTemplateData struct {
	Instance      core.Instance
	Image         string
	ContainerName string
	Ports         []core.PortAllocation
	Config        map[string]string
	Env           map[string]string
	EnvPairs      []EnvPair
	PUID          int
	PGID          int
	MemLimit      string
	MemReserve    string
	CPUs          string
	DataDir       string
	DataPath      string
	Command       string
}

type catalogEntry struct {
	manifest core.GameManifest
	tmpl     *template.Template
}

// Registry implements core.CatalogProvider backed by manifest.yaml and compose.yml.tmpl files.
type Registry struct {
	entries map[string]catalogEntry
}

// Compile-time check that Registry satisfies core.CatalogProvider.
var _ core.CatalogProvider = (*Registry)(nil)

// NewRegistry loads the embedded game catalog bundled in the binary.
func NewRegistry() (*Registry, error) {
	return NewRegistryFromFS(catalogassets.FS)
}

// NewRegistryFromFS loads game manifests and Compose templates from an fs.FS.
func NewRegistryFromFS(fsys fs.FS) (*Registry, error) {
	if fsys == nil {
		return nil, fmt.Errorf("%w: catalog filesystem is nil", core.ErrInvalidInput)
	}

	dirEntries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("read catalog root: %w", err)
	}

	entries := make(map[string]catalogEntry)
	funcs := template.FuncMap{
		"yamlQuote": yamlDoubleQuote,
	}

	for _, de := range dirEntries {
		if !de.IsDir() {
			continue
		}
		dirName := de.Name()
		manifestPath := path.Join(dirName, "manifest.yaml")
		tmplPath := path.Join(dirName, "compose.yml.tmpl")

		manifestRaw, err := fs.ReadFile(fsys, manifestPath)
		if err != nil {
			return nil, fmt.Errorf("read manifest %q: %w", manifestPath, err)
		}

		var manifest core.GameManifest
		if err := yaml.Unmarshal(manifestRaw, &manifest); err != nil {
			return nil, fmt.Errorf("parse manifest %q: %w", manifestPath, err)
		}
		if err := validateManifest(&manifest); err != nil {
			return nil, fmt.Errorf("invalid manifest %q: %w", manifestPath, err)
		}
		if _, exists := entries[manifest.ID]; exists {
			return nil, fmt.Errorf("%w: duplicate game id %q", core.ErrConflict, manifest.ID)
		}

		tmplRaw, err := fs.ReadFile(fsys, tmplPath)
		if err != nil {
			return nil, fmt.Errorf("read compose template %q: %w", tmplPath, err)
		}

		tmpl, err := template.New(manifest.ID).Funcs(funcs).Option("missingkey=error").Parse(string(tmplRaw))
		if err != nil {
			return nil, fmt.Errorf("parse compose template %q: %w", tmplPath, err)
		}

		entries[manifest.ID] = catalogEntry{
			manifest: manifest,
			tmpl:     tmpl,
		}
	}

	if len(entries) == 0 {
		return nil, fmt.Errorf("%w: no game manifests found in catalog", core.ErrNotFound)
	}

	return &Registry{entries: entries}, nil
}

// GetGame returns a copy of the GameManifest for the requested gameID.
func (r *Registry) GetGame(gameID string) (*core.GameManifest, error) {
	entry, ok := r.entries[strings.TrimSpace(gameID)]
	if !ok {
		return nil, fmt.Errorf("%w: game %q not found", core.ErrNotFound, gameID)
	}
	cp := cloneManifest(entry.manifest)
	return &cp, nil
}

// ListGames returns all available game manifests sorted by ID.
func (r *Registry) ListGames() ([]core.GameManifest, error) {
	ids := make([]string, 0, len(r.entries))
	for id := range r.entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	out := make([]core.GameManifest, 0, len(ids))
	for _, id := range ids {
		out = append(out, cloneManifest(r.entries[id].manifest))
	}
	return out, nil
}

// ValidateConfig checks required fields, types, and enum options for a game's config map.
func (r *Registry) ValidateConfig(gameID string, cfg map[string]string) error {
	entry, ok := r.entries[strings.TrimSpace(gameID)]
	if !ok {
		return fmt.Errorf("%w: game %q not found", core.ErrNotFound, gameID)
	}

	for _, field := range entry.manifest.ConfigSchema {
		val := resolveFieldValue(field, cfg)
		if field.Required && strings.TrimSpace(val) == "" {
			return fmt.Errorf("%w: config field %q is required for %s", core.ErrInvalidInput, field.Key, gameID)
		}
		if strings.TrimSpace(val) == "" {
			continue
		}

		switch strings.ToLower(field.Type) {
		case "int":
			if _, err := strconv.Atoi(strings.TrimSpace(val)); err != nil {
				return fmt.Errorf("%w: config field %q must be an integer, got %q", core.ErrInvalidInput, field.Key, val)
			}
		case "bool":
			if !isValidBool(val) {
				return fmt.Errorf("%w: config field %q must be a boolean, got %q", core.ErrInvalidInput, field.Key, val)
			}
			if strings.EqualFold(strings.TrimSpace(gameID), "minecraft") && strings.EqualFold(field.Key, "EULA") {
				if !strings.EqualFold(strings.TrimSpace(val), "true") {
					return fmt.Errorf("%w: Minecraft EULA must be accepted (TRUE), got %q", core.ErrInvalidInput, val)
				}
			}
		case "enum":
			if len(field.Options) > 0 && !containsString(field.Options, val) {
				return fmt.Errorf("%w: config field %q must be one of [%s], got %q", core.ErrInvalidInput, field.Key, strings.Join(field.Options, ", "), val)
			}
		case "string", "password", "":
			// Valid as string.
		default:
			return fmt.Errorf("%w: unsupported config field type %q for %q", core.ErrInvalidInput, field.Type, field.Key)
		}
	}

	return nil
}

// RenderCompose validates port/security invariants and renders the game's Compose YAML.
func (r *Registry) RenderCompose(gameID string, params core.ComposeRenderParams) ([]byte, error) {
	entry, ok := r.entries[strings.TrimSpace(gameID)]
	if !ok {
		return nil, fmt.Errorf("%w: game %q not found", core.ErrNotFound, gameID)
	}

	slug := strings.TrimSpace(params.Instance.Slug)
	if slug == "" || !validSlugRe.MatchString(slug) {
		return nil, fmt.Errorf("%w: invalid instance slug %q", core.ErrInvalidInput, params.Instance.Slug)
	}
	dataDir := strings.TrimSpace(params.Instance.DataDir)
	if dataDir == "" {
		return nil, fmt.Errorf("%w: instance data_dir is required", core.ErrInvalidInput)
	}

	puid := params.PUID
	if puid <= 0 {
		puid = 1000
	}
	pgid := params.PGID
	if pgid <= 0 {
		pgid = 1000
	}

	ports := params.Ports
	if len(ports) == 0 {
		ports = defaultPortAllocations(entry.manifest.Ports)
	}
	if err := validatePortAllocations(entry.manifest, ports); err != nil {
		return nil, err
	}

	image := strings.TrimSpace(params.Instance.Image)
	if image == "" {
		image = entry.manifest.Image
	}
	if image == "" {
		image = strings.TrimSpace(params.Config["IMAGE"])
	}
	if digest := strings.TrimSpace(params.Instance.ImageDigest); isPinnedImageDigest(digest) {
		image = digest
	}

	dataPath := strings.TrimSpace(params.Config["DATA_PATH"])
	if dataPath == "" {
		dataPath = "/data"
	}
	if !strings.HasPrefix(dataPath, "/") {
		return nil, fmt.Errorf("%w: container DATA_PATH must be an absolute path, got %q", core.ErrInvalidInput, dataPath)
	}
	command := strings.TrimSpace(params.Config["COMMAND"])

	ramReserveMB := params.Instance.RAMReservationMB
	if ramReserveMB <= 0 {
		ramReserveMB = entry.manifest.RAMFormula.BaseMB
	}
	ramLimitMB := params.Instance.RAMLimitMB
	if ramLimitMB <= 0 {
		ramLimitMB = entry.manifest.RAMFormula.RecommendedMB
		if ramLimitMB < ramReserveMB {
			ramLimitMB = ramReserveMB
		}
	}
	cpuLimit := params.Instance.CPULimit
	if cpuLimit <= 0 {
		cpuLimit = 2.0
	}

	mergedEnv, envPairs, err := buildEnv(entry.manifest, params.Config, params.Env, ramLimitMB)
	if err != nil {
		return nil, err
	}

	instCopy := params.Instance
	instCopy.Slug = slug
	instCopy.DataDir = dataDir

	data := composeTemplateData{
		Instance:      instCopy,
		Image:         image,
		ContainerName: "realmkeep-" + slug,
		Ports:         ports,
		Config:        params.Config,
		Env:           mergedEnv,
		EnvPairs:      envPairs,
		PUID:          puid,
		PGID:          pgid,
		MemLimit:      fmt.Sprintf("%dm", ramLimitMB),
		MemReserve:    fmt.Sprintf("%dm", ramReserveMB),
		CPUs:          strconv.FormatFloat(cpuLimit, 'f', -1, 64),
		DataDir:       dataDir,
		DataPath:      dataPath,
		Command:       command,
	}

	var buf bytes.Buffer
	if err := entry.tmpl.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("render compose template for %s: %w", gameID, err)
	}

	var parsed map[string]any
	if err := yaml.Unmarshal(buf.Bytes(), &parsed); err != nil {
		return nil, fmt.Errorf("rendered compose YAML invalid for %s: %w", gameID, err)
	}

	return buf.Bytes(), nil
}

// ValidateSaveFiles checks uploaded archive file paths against the game's SaveImportRule.
func (r *Registry) ValidateSaveFiles(gameID string, paths []string) (*core.SaveValidationResult, error) {
	entry, ok := r.entries[strings.TrimSpace(gameID)]
	if !ok {
		return nil, fmt.Errorf("%w: game %q not found", core.ErrNotFound, gameID)
	}

	if len(paths) == 0 {
		return &core.SaveValidationResult{
			Valid:  false,
			Reason: "archive contains no files",
		}, nil
	}

	cleanFiles := make([]string, 0, len(paths))
	for _, raw := range paths {
		normalized := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
		if normalized == "" || strings.HasSuffix(normalized, "/") {
			continue
		}
		if strings.HasPrefix(normalized, "/") {
			return &core.SaveValidationResult{
				Valid:  false,
				Reason: fmt.Sprintf("unsafe absolute path %q in save archive", raw),
			}, nil
		}
		cleaned := path.Clean(normalized)
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			return &core.SaveValidationResult{
				Valid:  false,
				Reason: fmt.Sprintf("unsafe path traversal %q in save archive", raw),
			}, nil
		}
		cleanFiles = append(cleanFiles, cleaned)
	}

	if len(cleanFiles) == 0 {
		return &core.SaveValidationResult{
			Valid:  false,
			Reason: "archive contains no regular files",
		}, nil
	}

	rule := entry.manifest.SaveImport
	if len(rule.RequiredFiles) > 0 {
		for _, p := range cleanFiles {
			base := path.Base(p)
			for _, req := range rule.RequiredFiles {
				if base == req {
					return &core.SaveValidationResult{
						Valid:         true,
						MatchedFile:   p,
						DetectedWorld: detectWorldDir(p),
					}, nil
				}
			}
		}
		return &core.SaveValidationResult{
			Valid:  false,
			Reason: fmt.Sprintf("missing required save file (%s)", strings.Join(rule.RequiredFiles, " or ")),
		}, nil
	}

	if len(rule.RequiredExtensions) > 0 {
		for _, p := range cleanFiles {
			base := path.Base(p)
			for _, ext := range rule.RequiredExtensions {
				if strings.HasSuffix(strings.ToLower(base), strings.ToLower(ext)) && len(base) > len(ext) {
					world := strings.TrimSuffix(base, base[len(base)-len(ext):])
					return &core.SaveValidationResult{
						Valid:         true,
						MatchedFile:   p,
						DetectedWorld: world,
					}, nil
				}
			}
		}
		return &core.SaveValidationResult{
			Valid:  false,
			Reason: fmt.Sprintf("missing required save file with extension (%s)", strings.Join(rule.RequiredExtensions, " or ")),
		}, nil
	}

	return &core.SaveValidationResult{
		Valid:       true,
		MatchedFile: cleanFiles[0],
	}, nil
}

func validateManifest(m *core.GameManifest) error {
	if strings.TrimSpace(m.ID) == "" {
		return fmt.Errorf("%w: manifest id is required", core.ErrInvalidInput)
	}
	if strings.TrimSpace(m.Name) == "" {
		return fmt.Errorf("%w: manifest name is required", core.ErrInvalidInput)
	}
	isCustom := strings.EqualFold(strings.TrimSpace(m.ID), "custom")
	hasImageField := hasConfigField(m.ConfigSchema, "IMAGE")
	if strings.TrimSpace(m.Image) == "" && !isCustom && !hasImageField {
		return fmt.Errorf("%w: manifest image is required", core.ErrInvalidInput)
	}
	if len(m.Ports) == 0 && !isCustom {
		return fmt.Errorf("%w: manifest %s must define at least one port", core.ErrInvalidInput, m.ID)
	}
	for _, p := range m.Ports {
		proto := strings.ToLower(p.Protocol)
		if proto != "tcp" && proto != "udp" {
			return fmt.Errorf("%w: invalid port protocol %q in %s", core.ErrInvalidInput, p.Protocol, m.ID)
		}
		if p.ContainerPort <= 0 || p.ContainerPort > 65535 {
			return fmt.Errorf("%w: invalid container_port %d in %s", core.ErrInvalidInput, p.ContainerPort, m.ID)
		}
		if p.DefaultHost <= 0 || p.DefaultHost > 65535 {
			return fmt.Errorf("%w: invalid default_host %d in %s", core.ErrInvalidInput, p.DefaultHost, m.ID)
		}
		if p.ExactPortMatch && p.DefaultHost != p.ContainerPort {
			return fmt.Errorf("%w: exact_port_match requires default_host == container_port in %s", core.ErrInvalidInput, m.ID)
		}
	}
	return nil
}

func validatePortAllocations(m core.GameManifest, ports []core.PortAllocation) error {
	byPurpose := make(map[string]core.PortSpec, len(m.Ports))
	byContainer := make(map[string]core.PortSpec, len(m.Ports))
	for _, spec := range m.Ports {
		byPurpose[strings.ToLower(spec.Purpose)] = spec
		key := fmt.Sprintf("%d/%s", spec.ContainerPort, strings.ToLower(spec.Protocol))
		byContainer[key] = spec
	}

	for _, p := range ports {
		proto := strings.ToLower(p.Protocol)
		if proto != "tcp" && proto != "udp" {
			return fmt.Errorf("%w: invalid port protocol %q", core.ErrInvalidInput, p.Protocol)
		}
		if p.HostPort <= 0 || p.HostPort > 65535 || p.ContainerPort <= 0 || p.ContainerPort > 65535 {
			return fmt.Errorf("%w: invalid port mapping %d:%d", core.ErrInvalidInput, p.HostPort, p.ContainerPort)
		}

		var spec *core.PortSpec
		if s, ok := byPurpose[strings.ToLower(p.Purpose)]; ok {
			spec = &s
		} else if s, ok := byContainer[fmt.Sprintf("%d/%s", p.ContainerPort, proto)]; ok {
			spec = &s
		}

		isInternal := (spec != nil && spec.Internal) || isInternalPurpose(p.Purpose)
		if isInternal && p.BindAddr != "127.0.0.1" {
			return fmt.Errorf("%w: internal port %q (%d/%s) must bind to 127.0.0.1, got %q", core.ErrInvalidInput, p.Purpose, p.ContainerPort, proto, p.BindAddr)
		}
		if p.BindAddr == "" {
			return fmt.Errorf("%w: port %q bind_addr is required", core.ErrInvalidInput, p.Purpose)
		}

		exactMatch := (spec != nil && spec.ExactPortMatch) || p.ExactPortMatch
		if exactMatch && p.HostPort != p.ContainerPort {
			return fmt.Errorf("%w: port %q requires exact_port_match (host %d != container %d)", core.ErrInvalidInput, p.Purpose, p.HostPort, p.ContainerPort)
		}
	}
	return nil
}

func defaultPortAllocations(specs []core.PortSpec) []core.PortAllocation {
	out := make([]core.PortAllocation, 0, len(specs))
	for _, s := range specs {
		bind := "0.0.0.0"
		if s.Internal || isInternalPurpose(s.Purpose) {
			bind = "127.0.0.1"
		}
		out = append(out, core.PortAllocation{
			Purpose:        s.Purpose,
			Protocol:       strings.ToLower(s.Protocol),
			HostPort:       s.DefaultHost,
			ContainerPort:  s.ContainerPort,
			BindAddr:       bind,
			ExactPortMatch: s.ExactPortMatch,
		})
	}
	return out
}

func buildEnv(m core.GameManifest, cfg, env map[string]string, ramLimitMB int64) (map[string]string, []EnvPair, error) {
	merged := make(map[string]string)
	keyToEnv := make(map[string]string, len(m.ConfigSchema))
	skippedKeys := make(map[string]bool)

	for _, f := range m.ConfigSchema {
		envKey := strings.TrimSpace(f.EnvVar)
		if envKey == "-" {
			skippedKeys[f.Key] = true
			continue
		}
		if envKey == "" {
			envKey = f.Key
		}
		keyToEnv[f.Key] = envKey
		if f.Default != "" {
			merged[envKey] = f.Default
		}
	}

	for k, v := range cfg {
		if skippedKeys[k] {
			continue
		}
		envKey := k
		if mapped, ok := keyToEnv[k]; ok {
			envKey = mapped
		}
		merged[envKey] = v
	}

	for k, v := range env {
		merged[k] = v
	}

	if strings.EqualFold(strings.TrimSpace(m.ID), "minecraft") {
		if v, ok := merged["EULA"]; ok && strings.EqualFold(strings.TrimSpace(v), "true") {
			merged["EULA"] = "TRUE"
		}
		if mem, ok := merged["MEMORY"]; !ok || strings.TrimSpace(mem) == "" || strings.EqualFold(strings.TrimSpace(mem), "auto") {
			merged["MEMORY"] = deriveMinecraftMemory(ramLimitMB)
		}
	}

	keys := make([]string, 0, len(merged))
	for k := range merged {
		if k == "PUID" || k == "PGID" {
			continue
		}
		if !validEnvKeyRe.MatchString(k) {
			return nil, nil, fmt.Errorf("%w: invalid environment variable key %q", core.ErrInvalidInput, k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	pairs := make([]EnvPair, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, EnvPair{Key: k, Value: merged[k]})
	}
	return merged, pairs, nil
}

func isPinnedImageDigest(digest string) bool {
	return validPinnedDigestRe.MatchString(strings.TrimSpace(digest))
}

func hasConfigField(schema []core.ConfigField, key string) bool {
	for _, f := range schema {
		if strings.EqualFold(strings.TrimSpace(f.Key), key) {
			return true
		}
	}
	return false
}

func deriveMinecraftMemory(ramLimitMB int64) string {
	var heapMB int64
	if ramLimitMB >= 2048 {
		heapMB = ramLimitMB - 1024
		if heapMB < 1024 {
			heapMB = 1024
		}
	} else if ramLimitMB > 512 {
		heapMB = ramLimitMB - 512
	} else if ramLimitMB > 0 {
		heapMB = ramLimitMB
	} else {
		heapMB = 3072
	}
	if heapMB%1024 == 0 {
		return fmt.Sprintf("%dG", heapMB/1024)
	}
	return fmt.Sprintf("%dM", heapMB)
}

func resolveFieldValue(field core.ConfigField, cfg map[string]string) string {
	if cfg != nil {
		if v, ok := cfg[field.Key]; ok {
			return v
		}
		if envVar := strings.TrimSpace(field.EnvVar); envVar != "" && envVar != "-" {
			if v, ok := cfg[envVar]; ok {
				return v
			}
		}
	}
	return field.Default
}

func isInternalPurpose(purpose string) bool {
	switch strings.ToLower(strings.TrimSpace(purpose)) {
	case "rcon", "rest":
		return true
	default:
		return false
	}
}

func isValidBool(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "true", "false", "1", "0", "yes", "no":
		return true
	default:
		return false
	}
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func detectWorldDir(filePath string) string {
	dir := path.Dir(filePath)
	if dir == "." || dir == "" || dir == "/" {
		return ""
	}
	return path.Base(dir)
}

func yamlDoubleQuote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func cloneManifest(m core.GameManifest) core.GameManifest {
	cp := m
	if m.Ports != nil {
		cp.Ports = append([]core.PortSpec(nil), m.Ports...)
	}
	if m.ConfigSchema != nil {
		cp.ConfigSchema = make([]core.ConfigField, len(m.ConfigSchema))
		for i, f := range m.ConfigSchema {
			cp.ConfigSchema[i] = f
			if f.Options != nil {
				cp.ConfigSchema[i].Options = append([]string(nil), f.Options...)
			}
		}
	}
	if m.PreBackupHooks != nil {
		cp.PreBackupHooks = append([]string(nil), m.PreBackupHooks...)
	}
	if m.PostBackupHooks != nil {
		cp.PostBackupHooks = append([]string(nil), m.PostBackupHooks...)
	}
	if m.SaveImport.RequiredFiles != nil {
		cp.SaveImport.RequiredFiles = append([]string(nil), m.SaveImport.RequiredFiles...)
	}
	if m.SaveImport.RequiredExtensions != nil {
		cp.SaveImport.RequiredExtensions = append([]string(nil), m.SaveImport.RequiredExtensions...)
	}
	return cp
}
