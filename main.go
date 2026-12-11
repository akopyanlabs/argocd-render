package main

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

//go:embed templates/*.yaml
var embeddedFS embed.FS

var (
	repoRoot        string
	cacheDir        string
	helmHome        string
	chartsDir       string
	configFile      string
	debugMode       bool
	appVersion      = "dev"
	stageAppsDir    = "apps"
	renderedAppsDir = "apps"

	// Default Application settings (overridable per-app via app.yaml)
	defaultFinalizers = []string{"resources-finalizer.argocd.argoproj.io"}
	// defaultPrune is the default for apps, rbac and networkpolicy. Namespaces
	// override this to false (see applyAppSettings callers) because pruning a
	// namespace deletes everything inside it.
	defaultPrune    = true
	defaultSelfHeal = true
	// pruneFalse is passed to applyAppSettings to pin prune=false for resources
	// where automated pruning is destructive (namespaces).
	pruneFalse         = false
	defaultSyncOptions = []string{"ServerSideApply=true", "RespectIgnoreDifferences=true"}

	kubernetesResourcesChart = "kubernetes-resources"
)

// --- Terminal colors (plain output for pipes/CI, opt-out via NO_COLOR) ---

const (
	ansiReset  = "\033[0m"
	ansiRed    = "\033[31m"
	ansiGreen  = "\033[32m"
	ansiYellow = "\033[33m"
)

var (
	colorStdout = detectColor(os.Stdout)
	colorStderr = detectColor(os.Stderr)
)

// detectColor reports whether the stream is an interactive terminal and the
// user hasn't opted out (NO_COLOR, TERM=dumb). Redirected output and CI logs
// stay plain so ANSI escapes don't pollute them.
func detectColor(f *os.File) bool {
	if _, ok := os.LookupEnv("NO_COLOR"); ok {
		return false
	}
	if os.Getenv("TERM") == "dumb" {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func paint(enabled bool, color, s string) string {
	if !enabled {
		return s
	}
	return color + s + ansiReset
}

func green(s string) string     { return paint(colorStdout, ansiGreen, s) }
func yellow(s string) string    { return paint(colorStdout, ansiYellow, s) }
func redErr(s string) string    { return paint(colorStderr, ansiRed, s) }
func yellowErr(s string) string { return paint(colorStderr, ansiYellow, s) }

type encryptedEntry struct {
	ciphertext string
	data       map[string]interface{}
}

func init() {
	cwd, _ := os.Getwd()
	repoRoot = cwd
	cacheDir = filepath.Join(repoRoot, ".render-cache")
	helmHome = filepath.Join(cacheDir, "helm")
	chartsDir = filepath.Join(repoRoot, "charts")
	configFile = yamlPath(filepath.Join(repoRoot, "projects", "root-project"))
}

var cachedConfig map[string]interface{}

func getConfig() map[string]interface{} {
	if cachedConfig != nil {
		return cachedConfig
	}
	if _, err := os.Stat(configFile); os.IsNotExist(err) {
		cachedConfig = make(map[string]interface{})
		return cachedConfig
	}
	data, err := os.ReadFile(configFile)
	if err != nil {
		cachedConfig = make(map[string]interface{})
		return cachedConfig
	}
	var m map[string]interface{}
	if err := yaml.Unmarshal(data, &m); err != nil {
		cachedConfig = make(map[string]interface{})
		return cachedConfig
	}
	if m == nil {
		m = make(map[string]interface{})
	}
	cachedConfig = m
	return cachedConfig
}

func getCfgString(keys ...string) string {
	m := getConfig()
	for i, k := range keys {
		v, ok := m[k]
		if !ok {
			return ""
		}
		if i == len(keys)-1 {
			s, _ := v.(string)
			return s
		}
		m, ok = v.(map[string]interface{})
		if !ok {
			return ""
		}
	}
	return ""
}

func validateConfig(stageMeta map[string]interface{}) {
	if _, ok := stageMeta["projectNamespace"]; !ok {
		return
	}
	missing := []string{}
	for _, key := range []struct {
		keys    []string
		display string
	}{
		{[]string{"argocd", "root-project"}, "argocd.root-project"},
		{[]string{"argocd", "root-repo-url"}, "argocd.root-repo-url"},
	} {
		if getCfgString(key.keys...) == "" {
			missing = append(missing, key.display)
		}
	}

	if len(missing) > 0 {
		if _, err := os.Stat(configFile); os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, redErr("ERROR")+": %s not found\n", configFile)
		} else {
			fmt.Fprintf(os.Stderr, redErr("ERROR")+": %s missing required fields:\n", configFile)
			for _, k := range missing {
				fmt.Fprintf(os.Stderr, "  - %s\n", k)
			}
		}
		fmt.Fprintf(os.Stderr, "\nRequired config example:\n")
		fmt.Fprintf(os.Stderr, "  argocd:\n")
		fmt.Fprintf(os.Stderr, "    root-namespace: argocd-system\n")
		fmt.Fprintf(os.Stderr, "    root-project: default\n")
		fmt.Fprintf(os.Stderr, "    root-repo-url: https://git.example.com/org/gitops.git\n")
		os.Exit(1)
	}
}

func helmEnv() []string {
	env := os.Environ()
	set := func(key, val string) {
		env = append(env, key+"="+val)
	}
	set("HELM_CONFIG_HOME", filepath.Join(helmHome, "config"))
	set("HELM_CACHE_HOME", filepath.Join(helmHome, "cache"))
	set("HELM_DATA_HOME", filepath.Join(helmHome, "data"))
	return env
}

func deepMerge(base, override map[string]interface{}) map[string]interface{} {
	result := make(map[string]interface{}, len(base))
	for k, v := range base {
		result[k] = v
	}
	for k, v := range override {
		if existing, ok := result[k]; ok {
			if em, ok := existing.(map[string]interface{}); ok {
				if vm, ok := v.(map[string]interface{}); ok {
					result[k] = deepMerge(em, vm)
					continue
				}
			}
		}
		result[k] = v
	}
	return result
}

func loadYAML(path string) map[string]interface{} {
	data, err := os.ReadFile(path)
	if err != nil {
		return make(map[string]interface{})
	}
	var m map[string]interface{}
	if err := yaml.Unmarshal(data, &m); err != nil {
		return make(map[string]interface{})
	}
	if m == nil {
		return make(map[string]interface{})
	}
	return m
}

func writeYAML(path string, data interface{}) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	// Traceability: every CR generated by argocd-render (Application,
	// AppProject) carries the version of the tool that produced it. Rendered
	// chart resources are NOT stamped — their labels belong to the chart.
	if m, ok := data.(map[string]interface{}); ok {
		if kind, _ := m["kind"].(string); kind == "Application" || kind == "AppProject" {
			meta, _ := m["metadata"].(map[string]interface{})
			if meta == nil {
				meta = make(map[string]interface{})
				m["metadata"] = meta
			}
			labels, _ := meta["labels"].(map[string]interface{})
			if labels == nil {
				labels = make(map[string]interface{})
				meta["labels"] = labels
			}
			labels["argocd-render-version"] = appVersion
		}
	}
	out, err := yaml.Marshal(data)
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0644)
}

// yamlPath resolves a base path (without extension) to the existing .yaml or
// .yml file. Returns the .yaml path by default when neither exists, so callers
// keep their original behavior on missing files.
func yamlPath(base string) string {
	if _, err := os.Stat(base + ".yaml"); err == nil {
		return base + ".yaml"
	}
	if _, err := os.Stat(base + ".yml"); err == nil {
		return base + ".yml"
	}
	return base + ".yaml"
}

// chartValuesFile returns "values.yaml" or "values.yml" depending on which
// exists in chartDir. Used for valueFiles entries that are relative to the
// chart path.
func chartValuesFile(chartDir string) string {
	if _, err := os.Stat(filepath.Join(chartDir, "values.yaml")); err == nil {
		return "values.yaml"
	}
	if _, err := os.Stat(filepath.Join(chartDir, "values.yml")); err == nil {
		return "values.yml"
	}
	return "values.yaml"
}

// yamlChartRelPath resolves a file under repoRoot to a path relative to the
// chart directory, keeping its existing extension (.yaml preferred over .yml).
// ArgoCD resolves helm valueFiles relative to the chart path, so paths must
// climb out of the chart dir (e.g. ../../projects/.../values.yaml).
func yamlChartRelPath(chartDir, absFile string) string {
	rel, _ := filepath.Rel(chartDir, absFile)
	return rel
}

// --- Template rendering ---

func renderTemplate(templateName string, vars map[string]string) (map[string]interface{}, error) {
	data, err := embeddedFS.ReadFile("templates/" + templateName)
	if err != nil {
		return nil, fmt.Errorf("read template %s: %w", templateName, err)
	}
	s := string(data)
	for k, v := range vars {
		s = strings.ReplaceAll(s, "${"+k+"}", v)
	}
	var result map[string]interface{}
	if err := yaml.Unmarshal([]byte(s), &result); err != nil {
		return nil, fmt.Errorf("parse template %s: %w\n%s", templateName, err, s)
	}
	return result, nil
}

// --- SOPS ---

func decryptSOPS(filePath string) (map[string]interface{}, error) {
	cmd := exec.Command("sops", "-d", filePath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("sops -d %s: %s", filePath, strings.TrimSpace(string(out)))
	}
	var m map[string]interface{}
	if err := yaml.Unmarshal(out, &m); err != nil {
		return nil, fmt.Errorf("parse decrypted %s: %w", filePath, err)
	}
	if m == nil {
		return make(map[string]interface{}), nil
	}
	return m, nil
}

func decryptContent(ciphertext string) (string, error) {
	tmp, err := os.CreateTemp("", "sops-dec-*.yaml")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.WriteString(ciphertext); err != nil {
		tmp.Close()
		return "", err
	}
	tmp.Close()
	cmd := exec.Command("sops", "-d", "--input-type", "yaml", "--output-type", "yaml", tmpPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func isSOPSEncrypted(filePath string) bool {
	f, err := os.Open(filePath)
	if err != nil {
		return false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "sops:") {
			return true
		}
	}
	return false
}

func saveEncryptedFiles(outputDir string, kinds []string) map[string]encryptedEntry {
	saved := make(map[string]encryptedEntry)
	for _, kind := range kinds {
		kindDir := filepath.Join(outputDir, kind)
		entries, err := os.ReadDir(kindDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".yaml") && !strings.HasSuffix(e.Name(), ".yml") {
				continue
			}
			fp := filepath.Join(kindDir, e.Name())
			if !isSOPSEncrypted(fp) {
				continue
			}
			ciphertext, err := os.ReadFile(fp)
			if err != nil {
				continue
			}
			plain, err := decryptContent(string(ciphertext))
			if err != nil {
				continue
			}
			var data map[string]interface{}
			if err := yaml.Unmarshal([]byte(plain), &data); err != nil {
				continue
			}
			saved[e.Name()] = encryptedEntry{ciphertext: string(ciphertext), data: data}
		}
	}
	return saved
}

func encryptSOPSSecrets(outputDir string, kinds []string, saved map[string]encryptedEntry) {
	info, err := os.Stat(outputDir)
	if err != nil || !info.IsDir() {
		return
	}
	for _, kind := range kinds {
		kindDir := filepath.Join(outputDir, kind)
		entries, err := os.ReadDir(kindDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".yaml") && !strings.HasSuffix(e.Name(), ".yml") {
				continue
			}
			fp := filepath.Join(kindDir, e.Name())
			newPlain, err := os.ReadFile(fp)
			if err != nil {
				continue
			}
			if saved != nil {
				if entry, ok := saved[e.Name()]; ok {
					var newData map[string]interface{}
					if err := yaml.Unmarshal(newPlain, &newData); err == nil && deepEqualMap(newData, entry.data) {
						if err := os.WriteFile(fp, []byte(entry.ciphertext), 0644); err != nil {
							fmt.Fprintf(os.Stderr, "  "+yellowErr("WARNING")+" restore encrypted %s: %v\n", e.Name(), err)
						}
						continue
					}
				}
			}
			cmd := exec.Command("sops", "-e", "--input-type", "yaml", "--output-type", "yaml", fp)
			out, err := cmd.CombinedOutput()
			if err != nil {
				fmt.Fprintf(os.Stderr, "  "+yellowErr("WARNING")+" sops encrypt %s: %s\n", e.Name(), strings.TrimSpace(string(out)))
				continue
			}
			if err := os.WriteFile(fp, out, 0644); err != nil {
				fmt.Fprintf(os.Stderr, "  "+yellowErr("WARNING")+" write encrypted %s: %v\n", e.Name(), err)
			}
		}
	}
}

func deepEqualMap(a, b map[string]interface{}) bool {
	aj, _ := yaml.Marshal(a)
	bj, _ := yaml.Marshal(b)
	return string(aj) == string(bj)
}

// --- Discovery ---

func discoverStages(stageFilter string) []string {
	projectsDir := filepath.Join(repoRoot, "projects")
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		return nil
	}
	var stages []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		mainFile := yamlPath(filepath.Join(projectsDir, e.Name(), "main"))
		if _, err := os.Stat(mainFile); os.IsNotExist(err) {
			continue
		}
		if stageFilter != "" && e.Name() != stageFilter {
			continue
		}
		stages = append(stages, filepath.Join(projectsDir, e.Name()))
	}
	return stages
}

func discoverApps(stageDir, appFilter string) []string {
	appsDir := filepath.Join(stageDir, stageAppsDir)
	entries, err := os.ReadDir(appsDir)
	if err != nil {
		return nil
	}
	var apps []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		appFile := yamlPath(filepath.Join(appsDir, e.Name(), "app"))
		if _, err := os.Stat(appFile); os.IsNotExist(err) {
			continue
		}
		if appFilter != "" && e.Name() != appFilter {
			continue
		}
		apps = append(apps, filepath.Join(appsDir, e.Name()))
	}
	return apps
}

func discoverNamespaceNames(stageDir string) []string {
	nsDir := filepath.Join(stageDir, "namespaces")
	files := discoverInfraFiles(nsDir)
	seen := make(map[string]bool)
	var names []string
	for _, f := range files {
		data := loadYAML(f)
		name := ""
		if ns, ok := data["namespace"].(map[string]interface{}); ok {
			if n, ok := ns["name"].(string); ok {
				name = n
			}
		}
		if name == "" {
			if n, ok := data["name"].(string); ok {
				name = n
			}
		}
		if name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// --- Repos ---

func extractRepos(stageMeta map[string]interface{}) []map[string]interface{} {
	var repos []map[string]interface{}
	sources, _ := stageMeta["sourceRepos"].([]interface{})
	for _, s := range sources {
		entry, ok := s.(map[string]interface{})
		if !ok {
			continue
		}
		if _, ok := entry["url"]; ok {
			repos = append(repos, entry)
		}
	}
	repoURL, _ := stageMeta["repoUrl"].(string)
	rootRepoURL := getCfgString("argocd", "root-repo-url")
	if repoURL != "" && rootRepoURL != "" && repoURL != rootRepoURL {
		branch, _ := stageMeta["branch"].(string)
		if branch == "" {
			branch = "master"
		}
		repos = append(repos, map[string]interface{}{
			"url":    repoURL,
			"branch": branch,
			"path":   "rendered/argocd/applications",
		})
	}
	return repos
}

// collectSourceRepos builds the AppProject spec.sourceRepos list. It always
// starts with repoURL (the stage's git repo, with fallback handled by the
// caller) and appends plain URL strings from main.yaml's projectSourceRepos.
// projectSourceRepos is a list of helm-repository URLs (plain strings, not the
// {url,branch,path} objects used by the `sourceRepos` field for bootstrap
// Applications). Entries equal to repoURL are de-duplicated so the AppProject
// never lists the same URL twice.
func collectSourceRepos(repoURL string, stageMeta map[string]interface{}) []interface{} {
	out := []interface{}{repoURL}
	seen := map[string]bool{repoURL: true}
	extras, _ := stageMeta["projectSourceRepos"].([]interface{})
	for _, e := range extras {
		s, ok := e.(string)
		if !ok || s == "" {
			continue
		}
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// --- Infrastructure ---

func fileStem(path string) string {
	base := filepath.Base(path)
	ext := filepath.Ext(base)
	return strings.TrimSuffix(base, ext)
}

func loadInfraAppConfig(infraDir string) map[string]interface{} {
	configFile := yamlPath(filepath.Join(infraDir, "app"))
	if _, err := os.Stat(configFile); os.IsNotExist(err) {
		return nil
	}
	data := loadYAML(configFile)
	if len(data) == 0 {
		return nil
	}
	return map[string]interface{}{"application": data}
}

// hasArgocdRBAC reports whether any user or group in the aggregated rbac
// values carries argocdRoles (string or list) — i.e. the ArgoCD RBAC
// operator templates will render something and need argocdStage/argocdNamespace.
func hasArgocdRBAC(rbacValues map[string]interface{}) bool {
	for _, key := range []string{"users", "groups"} {
		entries, ok := rbacValues[key].(map[string]interface{})
		if !ok {
			continue
		}
		for _, v := range entries {
			m, ok := v.(map[string]interface{})
			if !ok {
				continue
			}
			switch roles := m["argocdRoles"].(type) {
			case string:
				if roles != "" {
					return true
				}
			case []interface{}:
				if len(roles) > 0 {
					return true
				}
			}
		}
	}
	return false
}

// argocdSubjectValues reduces users/groups to their argocdRoles field only —
// the sole input the argocd-rbac-operator templates consume. Kube-api fields
// (clusterRoles, namespaces, ...) stay behind: they belong to the <stage>-rbac
// Application on the TARGET cluster, while the operator CRs go to the HOME
// cluster and must not drag kube-api objects there. Empty (no subject
// references any role) → nil maps.
func argocdSubjectValues(values map[string]interface{}) (users, groups map[string]interface{}) {
	users = map[string]interface{}{}
	groups = map[string]interface{}{}
	for _, key := range []string{"users", "groups"} {
		entries, ok := values[key].(map[string]interface{})
		if !ok {
			continue
		}
		for name, v := range entries {
			m, ok := v.(map[string]interface{})
			if !ok {
				continue
			}
			roles := m["argocdRoles"]
			hasRoles := false
			switch r := roles.(type) {
			case string:
				hasRoles = r != ""
			case []interface{}:
				hasRoles = len(r) > 0
			}
			if hasRoles {
				entry := map[string]interface{}{"argocdRoles": roles}
				if key == "users" {
					users[name] = entry
				} else {
					groups[name] = entry
				}
			}
		}
	}
	if len(users) == 0 && len(groups) == 0 {
		return nil, nil
	}
	return users, groups
}

// hasReservedRBACKey reports whether any rbac values file carries the
// reserved top-level argocdRBAC key. The key is the split gate between the
// category's two template paths (kube-api RBAC vs argocd-rbac-operator CRs)
// and is managed EXCLUSIVELY by argocd-render via helm parameters. A user
// setting argocdRBAC.enabled in their own values would flip the gate of the
// <stage>-rbac Application (no --set protects the default there): kube-api
// RBAC would silently vanish from the target cluster and operator CRs would
// render on it. Prints the offending file and returns true (fail-closed).
func hasReservedRBACKey(files []string) bool {
	for _, f := range files {
		if data := loadYAML(f); data != nil {
			if _, ok := data["argocdRBAC"]; ok {
				rel, _ := filepath.Rel(repoRoot, f)
				fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" rbac: key \"argocdRBAC\" is reserved by argocd-render — remove it from %s, the rbac split is managed automatically\n", rel)
				return true
			}
		}
	}
	return false
}

// stageNamespaceList collects the namespaces declared in the stage
// namespaces/ category (union of namespace.name across files), sorted. It is
// the source of truth for the imagepullsecret namespace selector: ALL
// expansion and explicit-entry validation both resolve against this list.
func stageNamespaceList(stageDir string) []string {
	nsDir := filepath.Join(stageDir, "namespaces")
	var names []string
	seen := make(map[string]bool)
	for _, f := range discoverInfraFiles(nsDir) {
		data := loadYAML(f)
		if ns, ok := data["namespace"].(map[string]interface{}); ok {
			if n, ok := ns["name"].(string); ok && n != "" && !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
		}
	}
	sort.Strings(names)
	return names
}

// resolveImagePullSecretTargets validates the imagepullsecret namespace
// selector (values key imagePullSecret.namespaces) against the namespaces
// declared in the stage. ALL expands to the full declared list; an explicit
// list may only reference declared namespaces — fail-closed: a typo'd name
// would silently skip a namespace and break image pulls there, surfacing
// much later as ImagePullBackOff far away from the cause.
func resolveImagePullSecretTargets(selector interface{}, stageDir string) ([]string, error) {
	declared := stageNamespaceList(stageDir)
	switch v := selector.(type) {
	case nil:
		return nil, fmt.Errorf("imagePullSecret.namespaces is missing — use ALL or a list of namespace names")
	case string:
		if !strings.EqualFold(strings.TrimSpace(v), "ALL") {
			return nil, fmt.Errorf("imagePullSecret.namespaces: %q — use ALL or a list of namespace names", v)
		}
		if len(declared) == 0 {
			return nil, fmt.Errorf("imagePullSecret.namespaces: ALL, but no namespaces are declared in namespaces/")
		}
		return declared, nil
	case []interface{}:
		if len(declared) == 0 {
			return nil, fmt.Errorf("imagePullSecret.namespaces: explicit list, but no namespaces are declared in namespaces/")
		}
		if len(v) == 0 {
			return nil, fmt.Errorf("imagePullSecret.namespaces: empty list — use ALL or list namespaces")
		}
		declaredSet := make(map[string]bool, len(declared))
		for _, n := range declared {
			declaredSet[n] = true
		}
		var targets []string
		seen := make(map[string]bool)
		for _, item := range v {
			name, ok := item.(string)
			if !ok || strings.TrimSpace(name) == "" {
				return nil, fmt.Errorf("imagePullSecret.namespaces: entries must be non-empty strings")
			}
			name = strings.TrimSpace(name)
			if !declaredSet[name] {
				return nil, fmt.Errorf("imagePullSecret.namespaces: %q is not declared in namespaces/ (declared: %s)", name, strings.Join(declared, ", "))
			}
			if !seen[name] {
				seen[name] = true
				targets = append(targets, name)
			}
		}
		sort.Strings(targets)
		return targets, nil
	default:
		return nil, fmt.Errorf("imagePullSecret.namespaces: unsupported value — use ALL or a list of namespace names")
	}
}

// validateImagePullSecretValues checks the merged imagePullSecret config:
// at least one registry, every registry carries username+password.
// Credentials normally live in the SOPS-encrypted secrets.yaml layer —
// checking here turns a missing key into a local render error instead of a
// broken pull secret in the cluster.
func validateImagePullSecretValues(cfg map[string]interface{}) error {
	registries, _ := cfg["registries"].(map[string]interface{})
	if len(registries) == 0 {
		return fmt.Errorf("imagePullSecret.registries is empty — put credentials into imagepullsecret/secrets.yaml (SOPS)")
	}
	for reg, c := range registries {
		rc, ok := c.(map[string]interface{})
		if !ok {
			return fmt.Errorf("imagePullSecret.registries.%s: mapping expected", reg)
		}
		if u, _ := rc["username"].(string); strings.TrimSpace(u) == "" {
			return fmt.Errorf("imagePullSecret.registries.%s.username is empty", reg)
		}
		if p, _ := rc["password"].(string); strings.TrimSpace(p) == "" {
			return fmt.Errorf("imagePullSecret.registries.%s.password is empty", reg)
		}
	}
	return nil
}

// loadInfraValuesDecrypted merges the category's values/secrets files into
// one map, decrypting SOPS-encrypted ones via sops. A file that fails to
// read/decrypt/parse is SKIPPED and its error returned — files after it still
// load, so the caller can retry validation on the plain layer alone (default
// mode tolerates a missing local SOPS key, since the CMP decrypts
// in-cluster); full-render treats the error as fatal.
func loadInfraValuesDecrypted(files []string) (map[string]interface{}, error) {
	merged := make(map[string]interface{})
	var firstErr error
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("read %s: %w", filepath.Base(f), err)
			}
			continue
		}
		content := string(raw)
		if isSOPSEncrypted(f) {
			plain, err := decryptContent(content)
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("decrypt %s: %w", filepath.Base(f), err)
				}
				continue
			}
			content = plain
		}
		var data map[string]interface{}
		if err := yaml.Unmarshal([]byte(content), &data); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("parse %s: %w", filepath.Base(f), err)
			}
			continue
		}
		merged = deepMerge(merged, data)
	}
	return merged, firstErr
}

// prepareImagePullSecret merges + validates the imagepullsecret category and
// resolves its target namespaces (imagePullSecret.namespaces: ALL / explicit
// list). The targets select the set of per-namespace Applications; the chart
// itself never sees them — its Secret carries no metadata.namespace, ArgoCD
// places it by the Application destination. present=false means the category
// directory does not exist (or carries no values) — the caller skips it
// silently.
//
// Validation split by mode:
//   - full-render (requireDecrypt): decryption is mandatory — the chart
//     composes .dockerconfigjson from the credentials — and so is the full
//     credentials check (username/password per registry).
//   - default (requireDecrypt=false): the CMP decrypts in-cluster, so a
//     missing local age key is NOT fatal. The credentials check runs only
//     when the plaintext layer loaded cleanly; otherwise it is skipped with
//     a warning (chart required-guards catch incomplete credentials later,
//     at generate time inside the cluster). The namespace selector is always
//     validated — it is plain configuration, not a secret.
func prepareImagePullSecret(stageDir string, requireDecrypt bool) (values map[string]interface{}, targets []string, present bool, err error) {
	ipsDir := filepath.Join(stageDir, "imagepullsecret")
	files := discoverInfraFiles(ipsDir)
	if len(files) == 0 {
		return nil, nil, false, nil
	}
	present = true

	values, decErr := loadInfraValuesDecrypted(files)
	cfg, _ := values["imagePullSecret"].(map[string]interface{})

	if requireDecrypt {
		if decErr != nil {
			return values, nil, true, decErr
		}
		if cfg == nil {
			return values, nil, true, fmt.Errorf("no imagePullSecret key in imagepullsecret/values.yaml")
		}
		if err := validateImagePullSecretValues(cfg); err != nil {
			return values, nil, true, err
		}
	} else if decErr != nil {
		fmt.Fprintf(os.Stderr, "  "+yellowErr("WARNING")+" imagepullsecret: local decryption failed (%v) — credentials not validated locally, CMP decrypts in-cluster\n", decErr)
		if cfg == nil {
			return values, nil, true, decErr
		}
	} else if cfg == nil {
		return values, nil, true, fmt.Errorf("no imagePullSecret key in imagepullsecret/values.yaml")
	} else if err := validateImagePullSecretValues(cfg); err != nil {
		// Plaintext loaded cleanly — keep the early fail-closed check.
		return values, nil, true, err
	}

	targets, err = resolveImagePullSecretTargets(cfg["namespaces"], stageDir)
	if err != nil {
		return values, nil, true, err
	}
	return values, targets, true, nil
}

func discoverInfraFiles(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if e.Name() == "app.yaml" || e.Name() == "app.yml" {
			continue
		}
		if strings.HasSuffix(e.Name(), ".yaml") || strings.HasSuffix(e.Name(), ".yml") {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(files)
	return files
}

func discoverInfraFilesRecursive(dir string) []string {
	var files []string
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if d.Name() == "app.yaml" || d.Name() == "app.yml" {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".yaml") || strings.HasSuffix(d.Name(), ".yml") {
			files = append(files, path)
		}
		return nil
	})
	sort.Strings(files)
	return files
}

func renderProject(stageDir, stageName string, stageMeta map[string]interface{}) bool {
	chartDir := filepath.Join(chartsDir, kubernetesResourcesChart)
	if _, err := os.Stat(filepath.Join(chartDir, "Chart.yaml")); os.IsNotExist(err) {
		return false
	}

	// The stage matching argocd.root-project is the root AppProject itself —
	// it already exists in the cluster, so we must not render it.
	if rootProject := getCfgString("argocd", "root-project"); rootProject != "" && stageName == rootProject {
		return false
	}

	ns := getCfgString("argocd", "root-namespace")
	if ns == "" {
		ns = "argocd-system"
	}
	server, _ := stageMeta["server"].(string)
	if server == "" {
		server = "https://kubernetes.default.svc"
	}

	// Build destinations and sourceNamespaces from namespace files
	clusterName, _ := stageMeta["clusterName"].(string)
	nsNames := discoverNamespaceNames(stageDir)
	var destinations []interface{}
	var sourceNS []interface{}
	seenDest := make(map[string]bool)
	destKey := func(d map[string]interface{}) string {
		if n, ok := d["name"].(string); ok && n != "" {
			return "name:" + n
		}
		if s, ok := d["server"].(string); ok && s != "" {
			return "server:" + s
		}
		return ""
	}
	for _, n := range nsNames {
		dst := map[string]interface{}{"namespace": n}
		if clusterName != "" {
			// name-based: clusterName wins over server for all destinations
			dst["name"] = clusterName
		} else {
			dst["server"] = server
		}
		destinations = append(destinations, dst)
		seenDest[n+"|"+destKey(dst)] = true
		sourceNS = append(sourceNS, n)
	}

	// extraDestinations (main.yaml) extends the AppProject allowlist without
	// generating namespace Applications — deploy into namespaces the stage
	// does not own (e.g. kube-system). An entry inherits the stage destination
	// mode (clusterName → name, else server) unless server/name is explicit.
	if rawExtra, exists := stageMeta["extraDestinations"]; exists {
		extraList, ok := rawExtra.([]interface{})
		if !ok {
			fmt.Fprintln(os.Stderr, "  "+redErr("ERROR")+" extraDestinations: must be a list of {namespace: ...}")
			return false
		}
		for _, raw := range extraList {
			entry, ok := raw.(map[string]interface{})
			if !ok {
				fmt.Fprintln(os.Stderr, "  "+redErr("ERROR")+" extraDestinations: entry must be a map with \"namespace\"")
				return false
			}
			ns, _ := entry["namespace"].(string)
			if ns == "" {
				fmt.Fprintln(os.Stderr, "  "+redErr("ERROR")+" extraDestinations: entry without \"namespace\"")
				return false
			}
			dst := map[string]interface{}{"namespace": ns}
			if s, ok := entry["server"].(string); ok && s != "" {
				dst["server"] = s
			} else if n, ok := entry["name"].(string); ok && n != "" {
				dst["name"] = n
			} else if clusterName != "" {
				dst["name"] = clusterName
			} else {
				dst["server"] = server
			}
			key := ns + "|" + destKey(dst)
			if seenDest[key] {
				continue
			}
			seenDest[key] = true
			destinations = append(destinations, dst)
		}
	}

	repoURL, _ := stageMeta["repoUrl"].(string)
	// The project template renders only when sourceRepos is non-empty. Fall back
	// to the hub repo URL so every stage gets a project even without repoUrl.
	if repoURL == "" {
		repoURL = getCfgString("argocd", "root-repo-url")
	}
	projValues := map[string]interface{}{
		"projectName":                stageName,
		"projectNamespace":           ns,
		"description":                stageMeta["description"],
		"sourceRepos":                collectSourceRepos(repoURL, stageMeta),
		"destinations":               destinations,
		"clusterResourceWhitelist":   stageMeta["clusterResourceWhitelist"],
		"clusterResourceBlacklist":   stageMeta["clusterResourceBlacklist"],
		"namespaceResourceWhitelist": stageMeta["namespaceResourceWhitelist"],
		"namespaceResourceBlacklist": stageMeta["namespaceResourceBlacklist"],
		"sourceNamespaces":           sourceNS,
		"orphanedResources":          stageMeta["orphanedResources"],
	}

	projOutDir := filepath.Join(repoRoot, "rendered", "argocd", "projects")
	os.MkdirAll(projOutDir, 0755)
	if _, err := helmTemplateToDir(chartDir, "project", ns, projValues, projOutDir); err != nil {
		fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" render project: %v\n", err)
		return false
	}

	// helmTemplateToDir writes into a kind subdir (projects/<kind>/<name>.yaml).
	// Pick up the freshly rendered file from any subdir and move it to
	// projects/<stage>.yaml. Only consider files inside subdirs — files lying
	// directly in projOutDir are previously rendered projects of other stages
	// and must not be mistaken for this stage's output.
	projFile := ""
	filepath.WalkDir(projOutDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if filepath.Dir(path) == projOutDir {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".yaml") || strings.HasSuffix(d.Name(), ".yml") {
			projFile = path
		}
		return nil
	})
	if projFile != "" {
		targetPath := filepath.Join(projOutDir, stageName+".yaml")
		data, _ := os.ReadFile(projFile)
		os.RemoveAll(filepath.Dir(projFile))
		if err := os.WriteFile(targetPath, data, 0644); err != nil {
			fmt.Fprintf(os.Stderr, "  "+yellowErr("WARNING")+" write project %s: %v\n", stageName, err)
		}
	}

	// No per-stage Application CR for the project: a single bootstrap Application
	// (deployed out-of-band by ansible, pointing at rendered/argocd/projects) rolls
	// out all AppProjects, so generating a *-project.yaml Application per stage
	// would duplicate that responsibility.
	fmt.Printf("  "+green("Rendered")+" project (%d destinations)\n", len(destinations))
	return true
}

func renderInfraFullRender(stageDir, outputBase, stageName string, stageMeta map[string]interface{}, cliOverrides map[string]interface{}) map[string]bool {
	chartDir := filepath.Join(chartsDir, kubernetesResourcesChart)
	if _, err := os.Stat(filepath.Join(chartDir, "Chart.yaml")); os.IsNotExist(err) {
		return nil
	}

	// Infra Applications (rbac/networkpolicy/kyvernopolicy) are control-plane
	// scoped: destination.namespace = the ArgoCD root namespace, never
	// "default" (not in the AppProject allowlist, unsafe landing zone).
	infraNS := getCfgString("argocd", "root-namespace")
	if infraNS == "" {
		infraNS = "argocd-system"
	}

	active := make(map[string]bool)
	repoURL, _ := stageMeta["repoUrl"].(string)
	branch, _ := stageMeta["branch"].(string)
	server, _ := stageMeta["server"].(string)
	if server == "" {
		server = "https://kubernetes.default.svc"
	}
	stageProject, _ := stageMeta["project"].(string)
	if stageProject == "" {
		stageProject = stageName
	}
	rootProject := getCfgString("argocd", "root-project")
	if rootProject == "" {
		rootProject = "default"
	}
	hubRepoURL := getCfgString("argocd", "root-repo-url")
	if hubRepoURL == "" {
		hubRepoURL = repoURL
	}

	// Project rendered by renderProject() in renderStage — skipped here

	// 2. Namespaces (syncWave: 0, per file)
	nsDir := filepath.Join(stageDir, "namespaces")
	nsConfig := loadInfraAppConfig(nsDir)
	nsFiles := discoverInfraFiles(nsDir)
	for _, f := range nsFiles {
		values := loadYAML(f)
		if len(values) == 0 {
			continue
		}
		nsName := "default"
		if ns, ok := values["namespace"].(map[string]interface{}); ok {
			if n, ok := ns["name"].(string); ok {
				nsName = n
			}
		}
		outDir := filepath.Join(outputBase, "namespaces", nsName)
		os.RemoveAll(outDir)
		if _, err := helmTemplateToDir(chartDir, nsName, nsName, values, outDir); err != nil {
			fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" render namespace %s: %v\n", nsName, err)
			continue
		}
		appName := stageName + "-namespace-" + nsName
		active["namespace-"+nsName] = true
		app, _ := renderTemplate("application.yaml", map[string]string{
			"name":      appName,
			"sync_wave": "0",
			"stage":     stageName,
			"app_name":  "namespace-" + nsName,
			"project":   rootProject,
			"repo_url":  hubRepoURL,
			"branch":    branch,
			"path":      "rendered/" + stageName + "/namespaces/" + nsName,
			"server":    server,
			"namespace": nsName,
		})
		applyClusterDestination(app, stageMeta)
		if app != nil {
			applyAppSettings(app, nsConfig, &pruneFalse)
			argocdAppsDir := filepath.Join(repoRoot, "rendered", "argocd", "applications")
			writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
		}
		fmt.Printf("  "+green("Rendered")+" infra: namespace/%s\n", nsName)
	}

	// Cleanup stale namespace dirs
	nsOutPath := filepath.Join(outputBase, "namespaces")
	if entries, err := os.ReadDir(nsOutPath); err == nil {
		for _, e := range entries {
			if e.IsDir() && !active["namespace-"+e.Name()] {
				os.RemoveAll(filepath.Join(nsOutPath, e.Name()))
				fmt.Printf("  "+yellow("Removed")+": namespaces/%s\n", e.Name())
			}
		}
	}

	// 3. RBAC (syncWave: 1, aggregated). Split by destination scope:
	//   <stage>-rbac        — kube-api RBAC → the stage's TARGET cluster
	//                         (users' kubectl access lives where the workloads
	//                         live; honors clusterName);
	//   <stage>-argocd-rbac — argocd-rbac-operator CRs → the HOME cluster
	//                         (ArgoCD evaluates RBAC where it runs; the CRs
	//                         must sit in the root namespace there, never on a
	//                         remote cluster where the operator may not even
	//                         exist). The chart gate argocdRBAC.enabled keeps
	//                         each Application on its own template path.
	rbacDir := filepath.Join(stageDir, "rbac")
	rbacConfig := loadInfraAppConfig(rbacDir)
	rbacFiles := discoverInfraFilesRecursive(rbacDir)
	if len(rbacFiles) > 0 && !hasReservedRBACKey(rbacFiles) {
		rbacValues := make(map[string]interface{})
		for _, f := range rbacFiles {
			data := loadYAML(f)
			rbacValues = deepMerge(rbacValues, data)
		}
		if len(rbacValues) > 0 {
			argocdNS := getCfgString("argocd", "root-namespace")
			if argocdNS == "" {
				argocdNS = "argocd-system"
			}
			outDir := filepath.Join(outputBase, "rbac")
			os.RemoveAll(outDir)
			if _, err := helmTemplateToDir(chartDir, "rbac", infraNS, rbacValues, outDir); err != nil {
				fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" render rbac: %v\n", err)
			} else {
				appName := stageName + "-rbac"
				active["rbac"] = true
				app, _ := renderTemplate("application.yaml", map[string]string{
					"name":      appName,
					"sync_wave": "1",
					"stage":     stageName,
					"app_name":  "rbac",
					"project":   rootProject,
					"repo_url":  hubRepoURL,
					"branch":    branch,
					"path":      "rendered/" + stageName + "/rbac",
					"server":    server,
					"namespace": infraNS,
				})
				applyClusterDestination(app, stageMeta)
				if app != nil {
					applyAppSettings(app, rbacConfig, nil)
					argocdAppsDir := filepath.Join(repoRoot, "rendered", "argocd", "applications")
					writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
				}
				fmt.Printf("  "+green("Rendered")+" infra: rbac (%d files)\n", len(rbacFiles))
			}

			// Companion Application: argocd-rbac-operator CRs on the HOME
			// cluster. Values are reduced to argocdRoles only — kube-api
			// fields must not leak into the control-plane release (the chart
			// gate disables templates/rbac.yaml there anyway).
			if hasArgocdRBAC(rbacValues) {
				users, groups := argocdSubjectValues(rbacValues)
				if len(users) > 0 || len(groups) > 0 {
					argocdValues := map[string]interface{}{
						"argocdRBAC":      map[string]interface{}{"enabled": true},
						"argocdStage":     stageName,
						"argocdNamespace": argocdNS,
						"users":           users,
						"groups":          groups,
					}
					// Custom role libraries override the chart built-ins only
					// when actually defined (nil would shadow the defaults).
					if v, ok := rbacValues["argocdProjectRoles"]; ok && v != nil {
						argocdValues["argocdProjectRoles"] = v
					}
					if v, ok := rbacValues["argocdUserRoles"]; ok && v != nil {
						argocdValues["argocdUserRoles"] = v
					}
					outDir := filepath.Join(outputBase, "argocd-rbac")
					os.RemoveAll(outDir)
					if _, err := helmTemplateToDir(chartDir, "argocd-rbac", argocdNS, argocdValues, outDir); err != nil {
						fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" render argocd-rbac: %v\n", err)
					} else {
						appName := stageName + "-argocd-rbac"
						active["argocd-rbac"] = true
						app, _ := renderTemplate("application.yaml", map[string]string{
							"name":      appName,
							"sync_wave": "1",
							"stage":     stageName,
							"app_name":  "argocd-rbac",
							"project":   rootProject,
							"repo_url":  hubRepoURL,
							"branch":    branch,
							"path":      "rendered/" + stageName + "/argocd-rbac",
							// HOME cluster by definition — the stage's
							// clusterName/server must NOT be applied here.
							"server":    "https://kubernetes.default.svc",
							"namespace": argocdNS,
						})
						if app != nil {
							applyAppSettings(app, rbacConfig, nil)
							argocdAppsDir := filepath.Join(repoRoot, "rendered", "argocd", "applications")
							writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
						}
						fmt.Printf("  "+green("Rendered")+" infra: argocd-rbac (%d subjects, home cluster)\n", len(users)+len(groups))
					}
				}
			} else if !active["argocd-rbac"] {
				// argocdRoles gone from the category — sweep stale output
				os.RemoveAll(filepath.Join(outputBase, "argocd-rbac"))
			}
		}
	}

	// 4. NetworkPolicy (syncWave: 2, aggregated)
	npDir := filepath.Join(stageDir, "networkpolicy")
	npConfig := loadInfraAppConfig(npDir)
	npFiles := discoverInfraFiles(npDir)
	if len(npFiles) > 0 {
		npValues := make(map[string]interface{})
		for _, f := range npFiles {
			data := loadYAML(f)
			npValues = deepMerge(npValues, data)
		}
		if len(npValues) > 0 {
			outDir := filepath.Join(outputBase, "networkpolicy")
			os.RemoveAll(outDir)
			if _, err := helmTemplateToDir(chartDir, "networkpolicy", infraNS, npValues, outDir); err != nil {
				fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" render networkpolicy: %v\n", err)
			} else {
				appName := stageName + "-networkpolicy"
				active["networkpolicy"] = true
				app, _ := renderTemplate("application.yaml", map[string]string{
					"name":      appName,
					"sync_wave": "2",
					"stage":     stageName,
					"app_name":  "networkpolicy",
					"project":   rootProject,
					"repo_url":  hubRepoURL,
					"branch":    branch,
					"path":      "rendered/" + stageName + "/networkpolicy",
					"server":    server,
					"namespace": infraNS,
				})
				applyClusterDestination(app, stageMeta)
				if app != nil {
					applyAppSettings(app, npConfig, nil)
					argocdAppsDir := filepath.Join(repoRoot, "rendered", "argocd", "applications")
					writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
				}
				fmt.Printf("  "+green("Rendered")+" infra: networkpolicy (%d files)\n", len(npFiles))
			}
		}
	}

	// 5. Kyverno (syncWave: 3, aggregated)
	kyDir := filepath.Join(stageDir, "kyvernopolicy")
	kyConfig := loadInfraAppConfig(kyDir)
	kyFiles := discoverInfraFiles(kyDir)
	if len(kyFiles) > 0 {
		kyValues := make(map[string]interface{})
		for _, f := range kyFiles {
			kyValues = deepMerge(kyValues, loadYAML(f))
		}
		if len(kyValues) > 0 {
			outDir := filepath.Join(outputBase, "kyvernopolicy")
			os.RemoveAll(outDir)
			if _, err := helmTemplateToDir(chartDir, "kyvernopolicy", infraNS, kyValues, outDir); err != nil {
				fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" render kyvernopolicy: %v\n", err)
			} else {
				appName := stageName + "-kyvernopolicy"
				active["kyvernopolicy"] = true
				app, _ := renderTemplate("application.yaml", map[string]string{
					"name":      appName,
					"sync_wave": "3",
					"stage":     stageName,
					"app_name":  "kyvernopolicy",
					"project":   rootProject,
					"repo_url":  hubRepoURL,
					"branch":    branch,
					"path":      "rendered/" + stageName + "/kyvernopolicy",
					"server":    server,
					"namespace": infraNS,
				})
				applyClusterDestination(app, stageMeta)
				if app != nil {
					// Kyverno policies are mutated by admission webhooks —
					// without server-side diff ArgoCD sees perpetual drift.
					setAppAnnotation(app, "argocd.argoproj.io/compare-options", "ServerSideDiff=true,IncludeMutationWebhook=true")
					applyAppSettings(app, kyConfig, nil)
					argocdAppsDir := filepath.Join(repoRoot, "rendered", "argocd", "applications")
					writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
				}
				fmt.Printf("  "+green("Rendered")+" infra: kyvernopolicy (%d files)\n", len(kyFiles))
			}
		}
	}

	// 6. ServiceMesh (syncWave: 4). Two independent parts:
	//   - flat <svc>.yaml — helm values releases (chart via app.yaml chartName,
	//     one Application per file);
	//   - manifests/ — raw YAML applied as-is (one Application for the bundle,
	//     SOPS-encrypted docs supported, no chart needed).
	// Namespace chain: values file "namespace" → app.yaml "namespace" → default.
	// The dir-level app.yaml carries syncPolicy overrides for all of them.
	smDir := filepath.Join(stageDir, "servicemesh")
	smConfig := loadInfraAppConfig(smDir)
	smFiles := discoverInfraFiles(smDir)
	smManifests := manifestYAMLFiles(smDir)
	if len(smFiles) > 0 || len(smManifests) > 0 {
		smApp := loadYAML(yamlPath(filepath.Join(smDir, "app")))
		smChart, _ := smApp["chartName"].(string)
		smDefaultNS, _ := smApp["namespace"].(string)
		if len(smFiles) > 0 && smChart == "" {
			fmt.Println("  " + yellow("SKIP") + " servicemesh: no chartName in servicemesh/app.yaml (values files ignored)")
		} else {
			smChartDir := filepath.Join(chartsDir, smChart)
			if _, err := os.Stat(filepath.Join(smChartDir, "Chart.yaml")); len(smFiles) > 0 && os.IsNotExist(err) {
				fmt.Printf("  "+yellow("SKIP")+" servicemesh: chart not found: %s\n", smChart)
			} else {
				for _, f := range smFiles {
					stem := fileStem(f)
					values := loadYAML(f)
					if len(values) == 0 {
						continue
					}
					ns, _ := values["namespace"].(string)
					if ns == "" {
						ns = smDefaultNS
					}
					if ns == "" {
						ns = "default"
					}
					outDir := filepath.Join(outputBase, "servicemesh", stem)
					os.RemoveAll(outDir)
					if _, err := helmTemplateToDir(smChartDir, stem, ns, values, outDir); err != nil {
						fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" render servicemesh %s: %v\n", stem, err)
						continue
					}
					appName := stageName + "-servicemesh-" + stem
					active["servicemesh-"+stem] = true
					app, _ := renderTemplate("application.yaml", map[string]string{
						"name":      appName,
						"sync_wave": "4",
						"stage":     stageName,
						"app_name":  "servicemesh-" + stem,
						"project":   rootProject,
						"repo_url":  hubRepoURL,
						"branch":    branch,
						"path":      "rendered/" + stageName + "/servicemesh/" + stem,
						"server":    server,
						"namespace": ns,
					})
					applyClusterDestination(app, stageMeta)
					if app != nil {
						applyAppSettings(app, smConfig, nil)
						argocdAppsDir := filepath.Join(repoRoot, "rendered", "argocd", "applications")
						writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
					}
					fmt.Printf("  "+green("Rendered")+" infra: servicemesh/%s (chart %s, ns %s)\n", stem, smChart, ns)
				}
			}
		}

		// Raw manifests bundle (no chart involved)
		if len(smManifests) > 0 {
			outDir := filepath.Join(outputBase, "servicemesh", "manifests")
			hasSOPS := hasEncryptedManifest(smManifests)
			var saved map[string]encryptedEntry
			if hasSOPS {
				saved = saveEncryptedFiles(outDir, []string{"secret"})
			}
			os.RemoveAll(outDir)
			var buf bytes.Buffer
			for _, mf := range smManifests {
				data, err := os.ReadFile(mf)
				if err != nil {
					fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" read %s: %v\n", mf, err)
					continue
				}
				content := string(data)
				if isSOPSEncrypted(mf) {
					plain, err := decryptContent(content)
					if err != nil {
						fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" decrypt manifest %s: %v\n", mf, err)
						continue
					}
					content = plain
				}
				buf.WriteString(content)
				if !strings.HasSuffix(content, "\n") {
					buf.WriteString("\n")
				}
				buf.WriteString("---\n")
			}
			if _, err := writeDocs(buf.Bytes(), outDir, nil); err != nil {
				fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" render servicemesh manifests: %v\n", err)
			} else {
				if hasSOPS {
					encryptSOPSSecrets(outDir, []string{"secret"}, saved)
				}
				appName := stageName + "-servicemesh-manifests"
				active["servicemesh-manifests"] = true
				smNS := smDefaultNS
				if smNS == "" {
					smNS = "default"
				}
				app, _ := renderTemplate("application.yaml", map[string]string{
					"name":      appName,
					"sync_wave": "4",
					"stage":     stageName,
					"app_name":  "servicemesh-manifests",
					"project":   rootProject,
					"repo_url":  hubRepoURL,
					"branch":    branch,
					"path":      "rendered/" + stageName + "/servicemesh/manifests",
					"server":    server,
					"namespace": smNS,
				})
				applyClusterDestination(app, stageMeta)
				if app != nil && hasSOPS {
					removeNestedKey(app, "spec", "source", "directory")
					setNestedKey(app, map[string]interface{}{"name": "sops"}, "spec", "source", "plugin")
				}
				if app != nil {
					applyAppSettings(app, smConfig, nil)
					argocdAppsDir := filepath.Join(repoRoot, "rendered", "argocd", "applications")
					writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
				}
				fmt.Printf("  "+green("Rendered")+" infra: servicemesh/manifests (%d files)\n", len(smManifests))
			}
		}

		// Cleanup stale servicemesh output dirs
		smOutPath := filepath.Join(outputBase, "servicemesh")
		if entries, err := os.ReadDir(smOutPath); err == nil {
			for _, e := range entries {
				if e.IsDir() && !active["servicemesh-"+e.Name()] {
					os.RemoveAll(filepath.Join(smOutPath, e.Name()))
					fmt.Printf("  "+yellow("Removed")+": servicemesh/%s\n", e.Name())
				}
			}
		}
	}

	// 7. ImagePullSecret (syncWave: 1). One directory Application PER
	// namespace (like namespaces/): the chart renders a single namespace-less
	// Secret, ArgoCD places it into the Application's destination.
	// imagePullSecret.namespaces (ALL / explicit list, validated against
	// namespaces/) selects the Application set. The category lives on the
	// STAGE layer: resources land in the project namespaces, so project =
	// stage project and destination = the namespace itself. Creds live in
	// secrets*.yaml (SOPS): decrypted for local rendering, the rendered
	// Secrets are re-encrypted afterwards (same as servicemesh manifests).
	ipsValues, ipsTargets, ipsPresent, ipsErr := prepareImagePullSecret(stageDir, true)
	if ipsErr != nil {
		fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" imagepullsecret: %v\n", ipsErr)
	} else if ipsPresent {
		// Chart is fixed; a chartName override in app.yaml is unsupported.
		ipsApp := loadYAML(yamlPath(filepath.Join(stageDir, "imagepullsecret", "app")))
		if cn, _ := ipsApp["chartName"].(string); cn != "" && cn != kubernetesResourcesChart {
			fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" imagepullsecret: chartName %q not supported (chart is fixed: %s)\n", cn, kubernetesResourcesChart)
		} else {
			ipsConfig := loadInfraAppConfig(filepath.Join(stageDir, "imagepullsecret"))
			outBase := filepath.Join(outputBase, "imagepullsecret")
			targetSet := make(map[string]bool, len(ipsTargets))
			for _, ns := range ipsTargets {
				targetSet[ns] = true
			}
			argocdAppsDir := filepath.Join(repoRoot, "rendered", "argocd", "applications")
			rendered := 0
			for _, ns := range ipsTargets {
				outDir := filepath.Join(outBase, ns)
				saved := saveEncryptedFiles(outDir, []string{"secret"})
				os.RemoveAll(outDir)
				if _, err := helmTemplateToDir(chartDir, "imagepullsecret", ns, ipsValues, outDir); err != nil {
					fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" render imagepullsecret %s: %v\n", ns, err)
					continue
				}
				encryptSOPSSecrets(outDir, []string{"secret"}, saved)
				rendered++
				appName := stageName + "-imagepullsecret-" + ns
				active["imagepullsecret-"+ns] = true
				app, _ := renderTemplate("application.yaml", map[string]string{
					"name":      appName,
					"sync_wave": "1",
					"stage":     stageName,
					"app_name":  "imagepullsecret-" + ns,
					"project":   stageProject,
					"repo_url":  hubRepoURL,
					"branch":    branch,
					"path":      "rendered/" + stageName + "/imagepullsecret/" + ns,
					"server":    server,
					"namespace": ns,
				})
				applyClusterDestination(app, stageMeta)
				if app != nil {
					applyAppSettings(app, ipsConfig, nil)
					writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
				}
				fmt.Printf("  "+green("Rendered")+" infra: imagepullsecret/%s\n", ns)
			}
			// Cleanup stale namespace dirs (no longer targeted)
			if entries, err := os.ReadDir(outBase); err == nil {
				for _, e := range entries {
					if e.IsDir() && !targetSet[e.Name()] {
						os.RemoveAll(filepath.Join(outBase, e.Name()))
						fmt.Printf("  "+yellow("Removed")+": imagepullsecret/%s\n", e.Name())
					}
				}
			}
			if rendered > 0 {
				fmt.Printf("  "+green("Application")+": imagepullsecret (%d namespaces)\n", rendered)
			}
		}
	}

	return active
}

func renderInfraDefaultMode(stageDir, stageName string, stageMeta map[string]interface{}) map[string]bool {
	chartDir := filepath.Join(chartsDir, kubernetesResourcesChart)
	if _, err := os.Stat(filepath.Join(chartDir, "Chart.yaml")); os.IsNotExist(err) {
		return nil
	}

	infraNS := getCfgString("argocd", "root-namespace")
	if infraNS == "" {
		infraNS = "argocd-system"
	}

	active := make(map[string]bool)
	repoURL, _ := stageMeta["repoUrl"].(string)
	branch, _ := stageMeta["branch"].(string)
	server, _ := stageMeta["server"].(string)
	if server == "" {
		server = "https://kubernetes.default.svc"
	}
	rootProject := getCfgString("argocd", "root-project")
	if rootProject == "" {
		rootProject = "default"
	}
	stageProject, _ := stageMeta["project"].(string)
	if stageProject == "" {
		stageProject = stageName
	}
	hubRepoURL := getCfgString("argocd", "root-repo-url")
	if hubRepoURL == "" {
		hubRepoURL = repoURL
	}
	argocdAppsDir := filepath.Join(repoRoot, "rendered", "argocd", "applications")

	// Project rendered by renderProject() in renderStage — skipped here

	// 2. Namespaces (per file)
	nsDir := filepath.Join(stageDir, "namespaces")
	nsConfig := loadInfraAppConfig(nsDir)
	nsFiles := discoverInfraFiles(nsDir)
	for _, f := range nsFiles {
		data := loadYAML(f)
		if len(data) == 0 {
			continue
		}
		nsName := "default"
		if ns, ok := data["namespace"].(map[string]interface{}); ok {
			if n, ok := ns["name"].(string); ok {
				nsName = n
			}
		}
		appName := stageName + "-namespace-" + nsName
		active["namespace-"+nsName] = true
		chartDirAbs := filepath.Join(chartsDir, kubernetesResourcesChart)
		app, _ := renderTemplate("application-helm.yaml", map[string]string{
			"name":         appName,
			"sync_wave":    "0",
			"stage":        stageName,
			"app_name":     "namespace-" + nsName,
			"project":      rootProject,
			"repo_url":     hubRepoURL,
			"branch":       branch,
			"chart_path":   "charts/" + kubernetesResourcesChart,
			"chart_values": chartValuesFile(chartDirAbs),
			"values_path":  yamlChartRelPath(chartDirAbs, f),
			"release_name": nsName,
			"server":       server,
			"namespace":    nsName,
		})
		applyClusterDestination(app, stageMeta)
		if app != nil {
			prependChartValuesFiles(app, chartDirAbs)
			applyAppSettings(app, nsConfig, &pruneFalse)
			writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
		}
		fmt.Printf("  "+green("Application")+": namespace/%s (helm)\n", nsName)
	}

	// 3. RBAC (aggregated valueFiles). Split by destination scope:
	//   <stage>-rbac        — kube-api RBAC → the stage's TARGET cluster;
	//   <stage>-argocd-rbac — argocd-rbac-operator CRs → the HOME cluster
	//     (same valueFiles + helm.parameters; the chart gate
	//     argocdRBAC.enabled switches the template paths).
	rbacDir := filepath.Join(stageDir, "rbac")
	rbacConfig := loadInfraAppConfig(rbacDir)
	rbacFiles := discoverInfraFilesRecursive(rbacDir)
	if len(rbacFiles) > 0 && !hasReservedRBACKey(rbacFiles) {
		appName := stageName + "-rbac"
		active["rbac"] = true

		chartDirAbs := filepath.Join(chartsDir, kubernetesResourcesChart)
		chartValues := chartValuesFile(chartDirAbs)
		var relPaths []string
		for _, f := range rbacFiles {
			relPaths = append(relPaths, yamlChartRelPath(chartDirAbs, f))
		}

		app, _ := renderTemplate("application-helm.yaml", map[string]string{
			"name":         appName,
			"sync_wave":    "1",
			"stage":        stageName,
			"app_name":     "rbac",
			"project":      rootProject,
			"repo_url":     hubRepoURL,
			"branch":       branch,
			"chart_path":   "charts/" + kubernetesResourcesChart,
			"chart_values": chartValues,
			"values_path":  relPaths[0],
			"release_name": "rbac",
			"server":       server,
			"namespace":    infraNS,
		})
		applyClusterDestination(app, stageMeta)
		if app != nil && len(relPaths) > 1 {
			spec, _ := app["spec"].(map[string]interface{})
			if spec != nil {
				source, _ := spec["source"].(map[string]interface{})
				if source != nil {
					helm, _ := source["helm"].(map[string]interface{})
					if helm != nil {
						helm["valueFiles"] = append([]string{chartValues}, relPaths...)
					}
				}
			}
		}
		if app != nil {
			prependChartValuesFiles(app, chartDirAbs)
			applyAppSettings(app, rbacConfig, nil)
			writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
		}
		fmt.Printf("  "+green("Application")+": rbac (helm, %d files)\n", len(rbacFiles))

		// Companion Application: argocd-rbac-operator CRs on the HOME cluster.
		// Same values files; the gate argocdRBAC.enabled (helm.parameters)
		// switches the chart onto the operator templates, argocdStage/
		// argocdNamespace scope the CRs. Destination is ALWAYS in-cluster —
		// clusterName/server of the stage must not redirect control-plane
		// CRs to a remote cluster.
		aggregated := make(map[string]interface{})
		for _, f := range rbacFiles {
			aggregated = deepMerge(aggregated, loadYAML(f))
		}
		if hasArgocdRBAC(aggregated) {
			users, groups := argocdSubjectValues(aggregated)
			if len(users) > 0 || len(groups) > 0 {
				argocdNS := getCfgString("argocd", "root-namespace")
				if argocdNS == "" {
					argocdNS = "argocd-system"
				}
				appName := stageName + "-argocd-rbac"
				active["argocd-rbac"] = true
				app, _ := renderTemplate("application-helm.yaml", map[string]string{
					"name":         appName,
					"sync_wave":    "1",
					"stage":        stageName,
					"app_name":     "argocd-rbac",
					"project":      rootProject,
					"repo_url":     hubRepoURL,
					"branch":       branch,
					"chart_path":   "charts/" + kubernetesResourcesChart,
					"chart_values": chartValues,
					"values_path":  relPaths[0],
					"release_name": "argocd-rbac",
					"server":       "https://kubernetes.default.svc",
					"namespace":    argocdNS,
				})
				if app != nil && len(relPaths) > 1 {
					spec, _ := app["spec"].(map[string]interface{})
					if spec != nil {
						source, _ := spec["source"].(map[string]interface{})
						if source != nil {
							helm, _ := source["helm"].(map[string]interface{})
							if helm != nil {
								helm["valueFiles"] = append([]string{chartValues}, relPaths...)
							}
						}
					}
				}
				if app != nil {
					spec, _ := app["spec"].(map[string]interface{})
					if spec != nil {
						source, _ := spec["source"].(map[string]interface{})
						if source != nil {
							helm, _ := source["helm"].(map[string]interface{})
							if helm != nil {
								helm["parameters"] = []interface{}{
									map[string]interface{}{"name": "argocdRBAC.enabled", "value": "true"},
									map[string]interface{}{"name": "argocdStage", "value": stageName},
									map[string]interface{}{"name": "argocdNamespace", "value": argocdNS},
								}
							}
						}
					}
					prependChartValuesFiles(app, chartDirAbs)
					applyAppSettings(app, rbacConfig, nil)
					writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
				}
				fmt.Printf("  "+green("Application")+": argocd-rbac (helm, %d subjects, home cluster)\n", len(users)+len(groups))
			}
		}
	}

	// 4. NetworkPolicy (aggregated valueFiles)
	npDir := filepath.Join(stageDir, "networkpolicy")
	npConfig := loadInfraAppConfig(npDir)
	npFiles := discoverInfraFiles(npDir)
	if len(npFiles) > 0 {
		appName := stageName + "-networkpolicy"
		active["networkpolicy"] = true

		chartDirAbs := filepath.Join(chartsDir, kubernetesResourcesChart)
		chartValues := chartValuesFile(chartDirAbs)
		var relPaths []string
		for _, f := range npFiles {
			relPaths = append(relPaths, yamlChartRelPath(chartDirAbs, f))
		}

		app, _ := renderTemplate("application-helm.yaml", map[string]string{
			"name":         appName,
			"sync_wave":    "2",
			"stage":        stageName,
			"app_name":     "networkpolicy",
			"project":      rootProject,
			"repo_url":     hubRepoURL,
			"branch":       branch,
			"chart_path":   "charts/" + kubernetesResourcesChart,
			"chart_values": chartValues,
			"values_path":  relPaths[0],
			"release_name": "networkpolicy",
			"server":       server,
			"namespace":    infraNS,
		})
		applyClusterDestination(app, stageMeta)
		if app != nil && len(relPaths) > 1 {
			spec, _ := app["spec"].(map[string]interface{})
			if spec != nil {
				source, _ := spec["source"].(map[string]interface{})
				if source != nil {
					helm, _ := source["helm"].(map[string]interface{})
					if helm != nil {
						helm["valueFiles"] = append([]string{chartValues}, relPaths...)
					}
				}
			}
		}
		if app != nil {
			prependChartValuesFiles(app, chartDirAbs)
			applyAppSettings(app, npConfig, nil)
			writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
		}
		fmt.Printf("  "+green("Application")+": networkpolicy (helm, %d files)\n", len(npFiles))
	}

	// 5. Kyverno (syncWave: 3, aggregated valueFiles)
	kyDir := filepath.Join(stageDir, "kyvernopolicy")
	kyConfig := loadInfraAppConfig(kyDir)
	kyFiles := discoverInfraFiles(kyDir)
	if len(kyFiles) > 0 {
		appName := stageName + "-kyvernopolicy"
		active["kyvernopolicy"] = true

		chartDirAbs := filepath.Join(chartsDir, kubernetesResourcesChart)
		chartValues := chartValuesFile(chartDirAbs)
		var relPaths []string
		for _, f := range kyFiles {
			relPaths = append(relPaths, yamlChartRelPath(chartDirAbs, f))
		}

		app, _ := renderTemplate("application-helm.yaml", map[string]string{
			"name":         appName,
			"sync_wave":    "3",
			"stage":        stageName,
			"app_name":     "kyvernopolicy",
			"project":      rootProject,
			"repo_url":     hubRepoURL,
			"branch":       branch,
			"chart_path":   "charts/" + kubernetesResourcesChart,
			"chart_values": chartValues,
			"values_path":  relPaths[0],
			"release_name": "kyvernopolicy",
			"server":       server,
			"namespace":    infraNS,
		})
		applyClusterDestination(app, stageMeta)
		if app != nil && len(relPaths) > 1 {
			spec, _ := app["spec"].(map[string]interface{})
			if spec != nil {
				source, _ := spec["source"].(map[string]interface{})
				if source != nil {
					helm, _ := source["helm"].(map[string]interface{})
					if helm != nil {
						helm["valueFiles"] = append([]string{chartValues}, relPaths...)
					}
				}
			}
		}
		if app != nil {
			// Kyverno policies are mutated by admission webhooks —
			// without server-side diff ArgoCD sees perpetual drift.
			setAppAnnotation(app, "argocd.argoproj.io/compare-options", "ServerSideDiff=true,IncludeMutationWebhook=true")
			prependChartValuesFiles(app, chartDirAbs)
			applyAppSettings(app, kyConfig, nil)
			writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
		}
		fmt.Printf("  "+green("Application")+": kyvernopolicy (helm, %d files)\n", len(kyFiles))
	}

	// 6. ServiceMesh (syncWave: 4). Flat <svc>.yaml — helm values Applications
	// (chart via app.yaml chartName); manifests/ — one raw bundle Application
	// (directory source, plugin sops when encrypted docs present).
	// Namespace chain: values file "namespace" → app.yaml "namespace" → default.
	smDir := filepath.Join(stageDir, "servicemesh")
	smConfig := loadInfraAppConfig(smDir)
	smFiles := discoverInfraFiles(smDir)
	smManifests := manifestYAMLFiles(smDir)
	smHasSecrets := hasEncryptedManifest(smManifests)
	smApp := loadYAML(yamlPath(filepath.Join(smDir, "app")))
	smDefaultNS, _ := smApp["namespace"].(string)
	if len(smFiles) > 0 {
		smChart, _ := smApp["chartName"].(string)
		if smChart == "" {
			fmt.Println("  " + yellow("SKIP") + " servicemesh: no chartName in servicemesh/app.yaml (values files ignored)")
		} else {
			smChartDirAbs := filepath.Join(chartsDir, smChart)
			if _, err := os.Stat(filepath.Join(smChartDirAbs, "Chart.yaml")); os.IsNotExist(err) {
				fmt.Printf("  "+yellow("SKIP")+" servicemesh: chart not found: %s\n", smChart)
			} else {
				for _, f := range smFiles {
					stem := fileStem(f)
					values := loadYAML(f)
					if len(values) == 0 {
						continue
					}
					ns, _ := values["namespace"].(string)
					if ns == "" {
						ns = smDefaultNS
					}
					if ns == "" {
						ns = "default"
					}
					appName := stageName + "-servicemesh-" + stem
					active["servicemesh-"+stem] = true
					app, _ := renderTemplate("application-helm.yaml", map[string]string{
						"name":         appName,
						"sync_wave":    "4",
						"stage":        stageName,
						"app_name":     "servicemesh-" + stem,
						"project":      rootProject,
						"repo_url":     hubRepoURL,
						"branch":       branch,
						"chart_path":   "charts/" + smChart,
						"chart_values": chartValuesFile(smChartDirAbs),
						"values_path":  yamlChartRelPath(smChartDirAbs, f),
						"release_name": stem,
						"server":       server,
						"namespace":    ns,
					})
					applyClusterDestination(app, stageMeta)
					if app != nil {
						prependChartValuesFiles(app, smChartDirAbs)
						applyAppSettings(app, smConfig, nil)
						writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
					}
					fmt.Printf("  "+green("Application")+": servicemesh/%s (helm, chart %s, ns %s)\n", stem, smChart, ns)
				}
			}
		}
	}

	if len(smManifests) > 0 {
		appName := stageName + "-servicemesh-manifests"
		active["servicemesh-manifests"] = true
		meta := map[string]interface{}{
			"instanceName": "servicemesh-manifests",
			"namespace":    smDefaultNS,
			"project":      rootProject,
			"stage":        stageName,
			"hasSops":      smHasSecrets,
			"syncWave":     "4",
			"application":  smConfig["application"],
		}
		path := "projects/" + stageName + "/servicemesh/manifests"
		var app map[string]interface{}
		if smHasSecrets {
			app = generateSOPSApplication(meta, stageMeta, repoURL, branch, path)
		} else {
			app = generateAppApplication(meta, stageMeta, repoURL, branch, path)
		}
		if app != nil {
			writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
		}
		mode := "raw"
		if smHasSecrets {
			mode = "sops"
		}
		fmt.Printf("  "+green("Application")+": servicemesh/manifests (%s, %d files)\n", mode, len(smManifests))
	}

	// 7. ImagePullSecret (syncWave: 1) — one plugin sops Application PER
	// namespace (like namespaces/): all point at the same category dir (one
	// shared SOPS secrets.yaml), the CMP renders the fixed chart, and the
	// namespace-less Secret lands in each Application's destination namespace
	// (native ArgoCD placement). The category lives on the STAGE layer:
	// resources land in the project namespaces, so project = stage project.
	// app.yaml (chartName) is REQUIRED — the CMP argocd-render generator keys
	// off it — and so is SOPS content in the dir: discovery matches only
	// encrypted files, a plugin app without a discovery match never generates.
	_, ipsTargets, ipsPresent, ipsErr := prepareImagePullSecret(stageDir, false)
	if ipsErr != nil {
		fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" imagepullsecret: %v\n", ipsErr)
	} else if ipsPresent {
		ipsDir := filepath.Join(stageDir, "imagepullsecret")
		ipsFiles := discoverInfraFiles(ipsDir)
		ipsApp := loadYAML(yamlPath(filepath.Join(ipsDir, "app")))
		ipsChart, _ := ipsApp["chartName"].(string)
		switch {
		case ipsChart == "":
			fmt.Println("  " + yellow("SKIP") + " imagepullsecret: no chartName in imagepullsecret/app.yaml (expected: " + kubernetesResourcesChart + ")")
		case ipsChart != kubernetesResourcesChart:
			fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" imagepullsecret: chartName %q not supported (chart is fixed: %s)\n", ipsChart, kubernetesResourcesChart)
		case !hasEncryptedManifest(ipsFiles):
			fmt.Fprintln(os.Stderr, "  "+redErr("ERROR")+" imagepullsecret: no SOPS files — credentials must live in secrets.yaml (SOPS), otherwise CMP discovery would not match the plugin")
		default:
			ipsConfig := loadInfraAppConfig(ipsDir)
			for _, ns := range ipsTargets {
				appName := stageName + "-imagepullsecret-" + ns
				active["imagepullsecret-"+ns] = true
				meta := map[string]interface{}{
					"instanceName": "imagepullsecret-" + ns,
					"namespace":    ns,
					"project":      stageProject,
					"stage":        stageName,
					"hasSops":      true,
					"syncWave":     "1",
					"application":  ipsConfig["application"],
				}
				app := generateSOPSApplication(meta, stageMeta, repoURL, branch, "projects/"+stageName+"/imagepullsecret")
				if app != nil {
					writeYAML(filepath.Join(argocdAppsDir, appName+".yaml"), app)
				}
				fmt.Printf("  "+green("Application")+": imagepullsecret/%s (sops)\n", ns)
			}
		}
	}

	return active
}

// --- Values ---

func mergeValues(chartDir, envValuesFile string) map[string]interface{} {
	// Chart defaults (values.yaml) are intentionally NOT merged here: helm
	// loads them natively from chartDir, keeping them the lowest layer. The
	// merged map must contain only app-layer values — otherwise it (as the
	// last -f file) would override the chart layer (values-* extras, secrets).
	var values map[string]interface{}
	if envValuesFile != "" {
		if _, err := os.Stat(envValuesFile); err == nil {
			values = loadYAML(envValuesFile)
		}
	}
	if values == nil {
		values = make(map[string]interface{})
	}
	return values
}

// --- Helm dependency management ---

func depHash(chartDir string) string {
	h := md5.New()
	for _, name := range []string{"Chart.yaml", "requirements.yaml"} {
		data, err := os.ReadFile(filepath.Join(chartDir, name))
		if err != nil {
			continue
		}
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func helmDepBuild(chartDir string) bool {
	hashFile := filepath.Join(chartDir, ".dep.md5")
	currentHash := depHash(chartDir)
	if data, err := os.ReadFile(hashFile); err == nil && strings.TrimSpace(string(data)) == currentHash {
		fmt.Printf("  Up to date: %s\n", filepath.Base(chartDir))
		return true
	}
	fmt.Printf("  Building: %s\n", filepath.Base(chartDir))
	os.Remove(filepath.Join(chartDir, "Chart.lock"))
	chartsSub := filepath.Join(chartDir, "charts")
	if entries, err := os.ReadDir(chartsSub); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".tgz") {
				os.Remove(filepath.Join(chartsSub, e.Name()))
			}
		}
	}
	args := []string{"dep", "build", chartDir}
	if debugMode {
		args = append(args, "--debug")
	}
	cmd := exec.Command("helm", args...)
	cmd.Env = helmEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" helm dep build %s: %s\n", filepath.Base(chartDir), strings.TrimSpace(string(out)))
		return false
	}
	if err := os.WriteFile(hashFile, []byte(currentHash), 0644); err != nil {
		fmt.Fprintf(os.Stderr, "  "+yellowErr("WARNING")+" write dep cache %s: %v\n", filepath.Base(chartDir), err)
	}
	return true
}

func collectChartDirs(appFilter string) []string {
	entries, err := os.ReadDir(chartsDir)
	if err != nil {
		return nil
	}
	var dirs []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(chartsDir, e.Name(), "Chart.yaml")); os.IsNotExist(err) {
			continue
		}
		if appFilter != "" && e.Name() != appFilter {
			continue
		}
		dirs = append(dirs, filepath.Join(chartsDir, e.Name()))
	}
	return dirs
}

func prepareDeps(chartDirs []string) bool {
	fmt.Printf("  Building dependencies: %d charts\n", len(chartDirs))
	maxW := len(chartDirs)
	if maxW > 4 {
		maxW = 4
	}
	sem := make(chan struct{}, maxW)
	var mu sync.Mutex
	var failed []string
	var wg sync.WaitGroup
	for _, d := range chartDirs {
		d := d
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if !helmDepBuild(d) {
				mu.Lock()
				failed = append(failed, filepath.Base(d))
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(failed) > 0 {
		fmt.Fprintf(os.Stderr, "  "+redErr("FAILED")+": %s\n", strings.Join(failed, ", "))
		return false
	}
	return true
}

// cmdClean removes helm dependency artifacts and the render cache so the next
// render rebuilds everything from scratch. It clears, per chart dir:
//   - charts/       (vendored dependencies: .tgz archives and unpacked subcharts)
//   - Chart.lock    (helm dependency lockfile)
//   - .dep.md5      (argocd-render's dep-build skip marker)
//
// and the global cache at .render-cache/ (helm cache/config/data, dep hashes).
func cmdClean() {
	fmt.Println("Cleaning helm dependency artifacts and cache...")
	chartDirs := collectChartDirs("")
	for _, chartDir := range chartDirs {
		// charts/ — vendored dependencies (whole directory: .tgz + unpacked subcharts).
		// helm recreates it on the next `helm dep build`.
		chartsSub := filepath.Join(chartDir, "charts")
		if _, err := os.Stat(chartsSub); err == nil {
			if err := os.RemoveAll(chartsSub); err != nil {
				fmt.Fprintf(os.Stderr, "  "+yellowErr("WARNING")+" remove %s/charts: %v\n", filepath.Base(chartDir), err)
			} else {
				fmt.Printf("  "+yellow("Removed")+": %s/charts/\n", filepath.Base(chartDir))
			}
		}
		// Chart.lock and .dep.md5
		for _, name := range []string{"Chart.lock", ".dep.md5"} {
			if err := os.Remove(filepath.Join(chartDir, name)); err == nil {
				fmt.Printf("  "+yellow("Removed")+": %s/%s\n", filepath.Base(chartDir), name)
			}
		}
	}
	// Global render cache (helm cache/config/data + any stray state)
	if info, err := os.Stat(cacheDir); err == nil && info.IsDir() {
		if err := os.RemoveAll(cacheDir); err != nil {
			fmt.Fprintf(os.Stderr, "  "+yellowErr("WARNING")+" remove %s: %v\n", cacheDir, err)
		} else {
			rel, _ := filepath.Rel(repoRoot, cacheDir)
			fmt.Printf("  "+yellow("Removed")+": %s/\n", rel)
		}
	}
	if len(chartDirs) == 0 {
		fmt.Println("  No charts found")
	}
	fmt.Println(green("Done."))
}

// --- Rendering ---

// chartValuesExtras returns chart-layer multi-values files — values-*.yaml|yml
// directly inside chartDir (NOT the base values.yaml, NOT secrets*), sorted.
// These are chart-owned default layers, applied above values.yaml and below
// app values.
func chartValuesExtras(chartDir string) []string {
	entries, err := os.ReadDir(chartDir)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ext := filepath.Ext(name)
		if (ext != ".yaml" && ext != ".yml") || !strings.HasPrefix(name, "values-") || strings.HasPrefix(name, "secrets") {
			continue
		}
		files = append(files, filepath.Join(chartDir, name))
	}
	sort.Strings(files)
	return files
}

// chartSecretFiles returns chart-layer secrets*.yaml|yml files (sorted) —
// potentially SOPS-encrypted secrets owned by the chart itself.
func chartSecretFiles(chartDir string) []string {
	entries, err := os.ReadDir(chartDir)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ext := filepath.Ext(name)
		if (ext != ".yaml" && ext != ".yml") || !strings.HasPrefix(name, "secrets") || name == ".sops.yaml" || name == ".sops.yml" {
			continue
		}
		files = append(files, filepath.Join(chartDir, name))
	}
	sort.Strings(files)
	return files
}

func helmTemplateToDir(chartDir, releaseName, namespace string, valuesData map[string]interface{}, outputDir string) ([]string, error) {
	tmp, err := os.CreateTemp("", "values-*.yaml")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	valBytes, _ := yaml.Marshal(valuesData)
	tmp.Write(valBytes)
	tmp.Close()

	// Chart layer: values-* extras and secrets* inside the chart dir are
	// applied BEFORE the merged values file — the app layer wins. SOPS-
	// encrypted chart secrets are decrypted into temp files (plain helm
	// cannot read ciphertext).
	var layerFiles []string
	layerFiles = append(layerFiles, chartValuesExtras(chartDir)...)
	for _, f := range chartSecretFiles(chartDir) {
		if !isSOPSEncrypted(f) {
			layerFiles = append(layerFiles, f)
			continue
		}
		ciphertext, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("read chart secret %s: %w", f, err)
		}
		plain, err := decryptContent(string(ciphertext))
		if err != nil {
			return nil, fmt.Errorf("decrypt chart secret %s: %w", f, err)
		}
		t, err := os.CreateTemp("", "chart-secret-*.yaml")
		if err != nil {
			return nil, err
		}
		t.WriteString(plain)
		t.Close()
		defer os.Remove(t.Name())
		layerFiles = append(layerFiles, t.Name())
	}

	args := []string{"template", releaseName, chartDir}
	for _, f := range layerFiles {
		args = append(args, "-f", f)
	}
	args = append(args, "-f", tmpPath, "--namespace", namespace, "--include-crds")
	if debugMode {
		args = append(args, "--debug")
	}
	cmd := exec.Command("helm", args...)
	cmd.Env = helmEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("helm template %s: %s", releaseName, strings.TrimSpace(string(out)))
	}

	os.MkdirAll(outputDir, 0755)
	written, err := writeDocs(out, outputDir, nil)
	if err != nil {
		return nil, err
	}
	return written, nil
}

// writeDocs decodes a multi-doc YAML stream and writes every document to
// outputDir/<kind>/<name>.yaml. conflict holds object keys ("kind/name", kind
// lowercased) already rendered by another part of the app — hitting one is an
// error (helm chart and manifests/ must not define the same object). nil
// disables the check.
func writeDocs(data []byte, outputDir string, conflict map[string]bool) ([]string, error) {
	os.MkdirAll(outputDir, 0755)
	var written []string
	var conflictErr error
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var doc map[string]interface{}
		if err := decoder.Decode(&doc); err != nil {
			if err == io.EOF {
				break
			}
			continue
		}
		if doc == nil {
			continue
		}
		kind, _ := doc["kind"].(string)
		if kind == "" {
			kind = "Unknown"
		}
		name := "unnamed"
		if meta, ok := doc["metadata"].(map[string]interface{}); ok {
			if n, ok := meta["name"].(string); ok {
				name = n
			}
		}
		kindKey := strings.ToLower(kind)
		if conflict != nil {
			if conflict[kindKey+"/"+name] {
				conflictErr = fmt.Errorf("object %s/%s is defined by both the helm chart and manifests/", kind, name)
				break
			}
			conflict[kindKey+"/"+name] = true
		}
		kindDir := filepath.Join(outputDir, kindKey)
		os.MkdirAll(kindDir, 0755)
		outFile := filepath.Join(kindDir, name+".yaml")
		if err := writeYAML(outFile, doc); err != nil {
			fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" writing %s: %v\n", outFile, err)
			continue
		}
		written = append(written, outFile)
	}
	return written, conflictErr
}

// manifestYAMLFiles returns the sorted list of YAML files directly inside
// appDir/manifests (the raw part of a hybrid app). Empty when the dir is
// missing or has no YAML.
func manifestYAMLFiles(appDir string) []string {
	dir := filepath.Join(appDir, "manifests")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := filepath.Ext(e.Name())
		if ext != ".yaml" && ext != ".yml" {
			continue
		}
		files = append(files, filepath.Join(dir, e.Name()))
	}
	sort.Strings(files)
	return files
}

// appValuesFiles returns additional values override files of an app —
// values-<name>.yaml/yml (NOT the base values.yaml, NOT secrets*), sorted by
// filename. Merge order = sort order: chart values.yaml → values.yaml →
// values-*.yaml → secrets.yaml → --set.
func appValuesFiles(appDir string) []string {
	entries, err := os.ReadDir(appDir)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "values-") {
			continue
		}
		ext := filepath.Ext(name)
		if ext != ".yaml" && ext != ".yml" {
			continue
		}
		if strings.HasPrefix(name, "secrets") {
			continue
		}
		files = append(files, filepath.Join(appDir, name))
	}
	sort.Strings(files)
	return files
}

// hasEncryptedManifest reports whether any manifests/ file carries SOPS
// encryption — such an app needs the SOPS encrypt/decrypt cycle even without
// a helm secrets values file.
func hasEncryptedManifest(files []string) bool {
	for _, f := range files {
		if isSOPSEncrypted(f) {
			return true
		}
	}
	return false
}

// writtenObjects collects "kind/name" keys from an output dir laid out as
// <kind>/<name>.yaml — the collision set for the raw part of a hybrid app.
func writtenObjects(outputDir string) map[string]bool {
	keys := make(map[string]bool)
	entries, err := os.ReadDir(outputDir)
	if err != nil {
		return keys
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(outputDir, e.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			name := f.Name()
			ext := filepath.Ext(name)
			if ext != ".yaml" && ext != ".yml" {
				continue
			}
			keys[e.Name()+"/"+strings.TrimSuffix(name, ext)] = true
		}
	}
	return keys
}

func renderApp(stageDir, appDir, outputBase, stageProject string, cliOverrides map[string]interface{}) (string, string, map[string]interface{}) {
	appMeta := loadYAML(yamlPath(filepath.Join(appDir, "app")))
	instanceName := filepath.Base(appDir)
	chartName, _ := appMeta["chartName"].(string)
	namespace, _ := appMeta["namespace"].(string)
	project, _ := appMeta["project"].(string)
	if project == "" {
		project = stageProject
	}
	ignoreDiffs := appMeta["ignoreDifferences"]
	encryptKinds, _ := appMeta["encryptKinds"]
	syncWave, _ := appMeta["syncWave"].(string)
	if syncWave == "" {
		syncWave = "10"
	}
	stageName := filepath.Base(stageDir)

	// Hybrid apps: the helm part (chartName in app.yaml) and the raw part
	// (manifests/ dir) are independent — an app may have either or both.
	manifests := manifestYAMLFiles(appDir)
	if chartName == "" && len(manifests) == 0 {
		return "skip", instanceName, nil
	}
	chartDir := filepath.Join(chartsDir, chartName)
	if chartName != "" {
		if _, err := os.Stat(chartDir); os.IsNotExist(err) {
			return "skip", instanceName, nil
		}
	}

	appOutput := filepath.Join(outputBase, renderedAppsDir, instanceName)
	hasSOPS := false
	var values map[string]interface{}
	if chartName != "" {
		envValues := yamlPath(filepath.Join(appDir, "values"))
		values = mergeValues(chartDir, envValues)
		// additional override files: values-*.yaml in filename order
		for _, f := range appValuesFiles(appDir) {
			values = deepMerge(values, loadYAML(f))
		}
		secretsFile := yamlPath(filepath.Join(appDir, "secrets"))
		if _, err := os.Stat(secretsFile); err == nil {
			hasSOPS = true
			secrets, err := decryptSOPS(secretsFile)
			if err != nil {
				fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" decrypt %s: %v\n", secretsFile, err)
				return "error", instanceName, nil
			}
			values = deepMerge(values, secrets)
		}
		// --set overrides only affect the helm part; raw manifests have no values
		if len(cliOverrides) > 0 {
			values = deepMerge(values, cliOverrides)
		}
	}
	// SOPS-encrypted docs inside manifests/ count as secrets too
	if !hasSOPS && hasEncryptedManifest(manifests) {
		hasSOPS = true
	}
	// Chart-layer secrets (charts/<chart>/secrets*) force the SOPS pipeline:
	// full-render re-encrypts rendered Secret manifests (otherwise chart
	// secret values leak into rendered/ as plaintext) and the Application
	// gets the sops plugin so ArgoCD decrypts at sync.
	if !hasSOPS && chartName != "" && len(chartSecretFiles(filepath.Join(chartsDir, chartName))) > 0 {
		hasSOPS = true
	}

	var encryptKindsList []string
	if hasSOPS {
		if ekSlice, ok := encryptKinds.([]interface{}); ok {
			for _, v := range ekSlice {
				if s, ok := v.(string); ok {
					encryptKindsList = append(encryptKindsList, strings.ToLower(s))
				}
			}
		}
		if len(encryptKindsList) == 0 {
			encryptKindsList = []string{"secret"}
		}
	}

	var saved map[string]encryptedEntry
	if len(encryptKindsList) > 0 {
		saved = saveEncryptedFiles(appOutput, encryptKindsList)
	}

	os.RemoveAll(appOutput)

	if chartName != "" {
		if _, err := helmTemplateToDir(chartDir, instanceName, namespace, values, appOutput); err != nil {
			fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" render %s: %v\n", instanceName, err)
			return "error", instanceName, nil
		}
	}

	if len(manifests) > 0 {
		var buf bytes.Buffer
		for _, mf := range manifests {
			data, err := os.ReadFile(mf)
			if err != nil {
				fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" read %s: %v\n", mf, err)
				return "error", instanceName, nil
			}
			content := string(data)
			if isSOPSEncrypted(mf) {
				plain, err := decryptContent(content)
				if err != nil {
					fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" decrypt manifest %s: %v\n", mf, err)
					return "error", instanceName, nil
				}
				content = plain
			}
			buf.WriteString(content)
			if !strings.HasSuffix(content, "\n") {
				buf.WriteString("\n")
			}
			buf.WriteString("---\n")
		}
		if _, err := writeDocs(buf.Bytes(), appOutput, writtenObjects(appOutput)); err != nil {
			fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" render %s: %v\n", instanceName, err)
			return "error", instanceName, nil
		}
	}

	if hasSOPS {
		encryptSOPSSecrets(appOutput, encryptKindsList, saved)
	}

	return "rendered", instanceName, map[string]interface{}{
		"instanceName":      instanceName,
		"chartName":         chartName,
		"namespace":         namespace,
		"project":           project,
		"stage":             stageName,
		"ignoreDifferences": ignoreDiffs,
		"hasSops":           hasSOPS,
		"hasManifests":      len(manifests) > 0,
		"syncWave":          syncWave,
		"application":       appMeta["application"],
	}
}

// --- Application generation ---

func generateAppApplication(appMeta map[string]interface{}, stageMeta map[string]interface{}, repoURL, branch, path string) map[string]interface{} {
	stage, _ := appMeta["stage"].(string)
	instanceName, _ := appMeta["instanceName"].(string)
	namespace, _ := appMeta["namespace"].(string)
	project, _ := appMeta["project"].(string)
	server, _ := stageMeta["server"].(string)
	if server == "" {
		server = "https://kubernetes.default.svc"
	}
	syncWave, _ := appMeta["syncWave"].(string)
	if syncWave == "" {
		syncWave = "10"
	}

	app, err := renderTemplate("application.yaml", map[string]string{
		"name":      stage + "-" + instanceName,
		"sync_wave": syncWave,
		"stage":     stage,
		"app_name":  instanceName,
		"project":   project,
		"repo_url":  repoURL,
		"branch":    branch,
		"path":      path,
		"server":    server,
		"namespace": namespace,
	})
	applyClusterDestination(app, stageMeta)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" generate app application: %v\n", err)
		return nil
	}

	if hasSops, _ := appMeta["hasSops"].(bool); hasSops {
		removeNestedKey(app, "spec", "source", "directory")
		setNestedKey(app, map[string]interface{}{"name": "sops"}, "spec", "source", "plugin")
	}

	if ignoreDiffs, ok := appMeta["ignoreDifferences"]; ok && ignoreDiffs != nil {
		spec, _ := app["spec"].(map[string]interface{})
		if spec != nil {
			spec["ignoreDifferences"] = ignoreDiffs
		}
	}

	applyAppSettings(app, appMeta, nil)

	return app
}

// appendAppValuesFiles adds the app's values-*.yaml override files to the
// helm valueFiles of an Application (single source or first source of a
// multi-source). Base values.yaml stays ${values_path}; overrides follow it
// in filename order — the same merge order as full-render.
func appendAppValuesFiles(app map[string]interface{}, stage, instanceName string) {
	files := appValuesFiles(filepath.Join(repoRoot, "projects", stage, "apps", instanceName))
	if len(files) == 0 {
		return
	}
	spec, _ := app["spec"].(map[string]interface{})
	if spec == nil {
		return
	}
	var helm map[string]interface{}
	if sources, ok := spec["sources"].([]interface{}); ok && len(sources) > 0 {
		src, _ := sources[0].(map[string]interface{})
		helm, _ = src["helm"].(map[string]interface{})
	} else if source, ok := spec["source"].(map[string]interface{}); ok {
		helm, _ = source["helm"].(map[string]interface{})
	}
	if helm == nil {
		return
	}
	valueFiles, _ := helm["valueFiles"].([]interface{})
	for _, f := range files {
		valueFiles = append(valueFiles, "../../projects/"+stage+"/apps/"+instanceName+"/"+filepath.Base(f))
	}
	helm["valueFiles"] = valueFiles
}

func generateAppApplicationHelm(appMeta map[string]interface{}, stageMeta map[string]interface{}, repoURL, branch string) map[string]interface{} {
	stage, _ := appMeta["stage"].(string)
	instanceName, _ := appMeta["instanceName"].(string)
	chartName, _ := appMeta["chartName"].(string)
	namespace, _ := appMeta["namespace"].(string)
	project, _ := appMeta["project"].(string)
	server, _ := stageMeta["server"].(string)
	if server == "" {
		server = "https://kubernetes.default.svc"
	}
	syncWave, _ := appMeta["syncWave"].(string)
	if syncWave == "" {
		syncWave = "10"
	}

	valuesExt := ".yaml"
	if _, err := os.Stat(filepath.Join(repoRoot, "projects", stage, "apps", instanceName, "values.yml")); err == nil {
		valuesExt = ".yml"
	}
	chartDirAbs := filepath.Join(chartsDir, chartName)
	app, err := renderTemplate("application-helm.yaml", map[string]string{
		"name":         stage + "-" + instanceName,
		"sync_wave":    syncWave,
		"stage":        stage,
		"app_name":     instanceName,
		"project":      project,
		"repo_url":     repoURL,
		"branch":       branch,
		"chart_path":   "charts/" + chartName,
		"chart_values": chartValuesFile(chartDirAbs),
		"values_path":  "../../projects/" + stage + "/apps/" + instanceName + "/values" + valuesExt,
		"release_name": instanceName,
		"server":       server,
		"namespace":    namespace,
	})
	applyClusterDestination(app, stageMeta)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" generate helm application: %v\n", err)
		return nil
	}
	appendAppValuesFiles(app, stage, instanceName)
	prependChartValuesFiles(app, chartDirAbs)

	if ignoreDiffs, ok := appMeta["ignoreDifferences"]; ok && ignoreDiffs != nil {
		spec, _ := app["spec"].(map[string]interface{})
		if spec != nil {
			spec["ignoreDifferences"] = ignoreDiffs
		}
	}

	applyAppSettings(app, appMeta, nil)

	return app
}

// generateMixedApplication builds a multi-source Application for a hybrid app
// (helm chart + raw manifests/): the first source renders the chart with the
// app valueFiles, the second points at manifests/ as a plain directory.
func generateMixedApplication(appMeta map[string]interface{}, stageMeta map[string]interface{}, repoURL, branch string) map[string]interface{} {
	stage, _ := appMeta["stage"].(string)
	instanceName, _ := appMeta["instanceName"].(string)
	chartName, _ := appMeta["chartName"].(string)
	namespace, _ := appMeta["namespace"].(string)
	project, _ := appMeta["project"].(string)
	server, _ := stageMeta["server"].(string)
	if server == "" {
		server = "https://kubernetes.default.svc"
	}
	syncWave, _ := appMeta["syncWave"].(string)
	if syncWave == "" {
		syncWave = "10"
	}

	valuesExt := ".yaml"
	if _, err := os.Stat(filepath.Join(repoRoot, "projects", stage, "apps", instanceName, "values.yml")); err == nil {
		valuesExt = ".yml"
	}
	chartDirAbs := filepath.Join(chartsDir, chartName)
	app, err := renderTemplate("application-mixed.yaml", map[string]string{
		"name":           stage + "-" + instanceName,
		"sync_wave":      syncWave,
		"stage":          stage,
		"app_name":       instanceName,
		"project":        project,
		"repo_url":       repoURL,
		"branch":         branch,
		"chart_path":     "charts/" + chartName,
		"chart_values":   chartValuesFile(chartDirAbs),
		"values_path":    "../../projects/" + stage + "/apps/" + instanceName + "/values" + valuesExt,
		"manifests_path": "projects/" + stage + "/apps/" + instanceName + "/manifests",
		"release_name":   instanceName,
		"server":         server,
		"namespace":      namespace,
	})
	applyClusterDestination(app, stageMeta)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" generate mixed application: %v\n", err)
		return nil
	}
	appendAppValuesFiles(app, stage, instanceName)
	prependChartValuesFiles(app, chartDirAbs)

	if ignoreDiffs, ok := appMeta["ignoreDifferences"]; ok && ignoreDiffs != nil {
		spec, _ := app["spec"].(map[string]interface{})
		if spec != nil {
			spec["ignoreDifferences"] = ignoreDiffs
		}
	}

	applyAppSettings(app, appMeta, nil)

	return app
}

func generateSOPSApplication(appMeta map[string]interface{}, stageMeta map[string]interface{}, repoURL, branch, path string) map[string]interface{} {
	stage, _ := appMeta["stage"].(string)
	instanceName, _ := appMeta["instanceName"].(string)
	namespace, _ := appMeta["namespace"].(string)
	project, _ := appMeta["project"].(string)
	server, _ := stageMeta["server"].(string)
	if server == "" {
		server = "https://kubernetes.default.svc"
	}
	syncWave, _ := appMeta["syncWave"].(string)
	if syncWave == "" {
		syncWave = "10"
	}

	app, err := renderTemplate("application.yaml", map[string]string{
		"name":      stage + "-" + instanceName,
		"sync_wave": syncWave,
		"stage":     stage,
		"app_name":  instanceName,
		"project":   project,
		"repo_url":  repoURL,
		"branch":    branch,
		"path":      path,
		"server":    server,
		"namespace": namespace,
	})
	applyClusterDestination(app, stageMeta)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" generate sops application: %v\n", err)
		return nil
	}

	removeNestedKey(app, "spec", "source", "directory")
	setNestedKey(app, map[string]interface{}{"name": "sops"}, "spec", "source", "plugin")

	if ignoreDiffs, ok := appMeta["ignoreDifferences"]; ok && ignoreDiffs != nil {
		spec, _ := app["spec"].(map[string]interface{})
		if spec != nil {
			spec["ignoreDifferences"] = ignoreDiffs
		}
	}

	applyAppSettings(app, appMeta, nil)

	return app
}

func generateRepoApplication(stageName string, stageMeta map[string]interface{}, repoConf map[string]interface{}, branch, repoName string) map[string]interface{} {
	repoURL, _ := repoConf["url"].(string)
	repoBranch, _ := repoConf["branch"].(string)
	if repoBranch == "" {
		repoBranch = branch
	}
	repoPath, _ := repoConf["path"].(string)
	if repoPath == "" {
		repoPath = "rendered/argocd/applications"
	}
	server, _ := stageMeta["server"].(string)
	if server == "" {
		server = "https://kubernetes.default.svc"
	}
	stageProject, _ := stageMeta["project"].(string)
	if stageProject == "" {
		stageProject = stageName
	}
	// Two DIFFERENT namespaces:
	//   - projectNS  — destination.namespace: where the bootstrap creates
	//     child Applications ON THE TARGET CLUSTER (projectNamespace
	//     override, else root-namespace).
	//   - metaNS     — metadata.namespace: where the bootstrap CR itself
	//     lives — ON THE HOME CLUSTER, where ArgoCD runs (it must be able to
	//     create the CR there), so always the control-plane namespace.
	projectNS, _ := stageMeta["projectNamespace"].(string)
	if projectNS == "" {
		projectNS = getCfgString("argocd", "root-namespace")
		if projectNS == "" {
			projectNS = "argocd-system"
		}
	}
	metaNS := getCfgString("argocd", "root-namespace")
	if metaNS == "" {
		metaNS = "argocd-system"
	}
	// Per-entry override (sourceRepos[].namespace): where THIS repo's bootstrap
	// lives and creates child Applications on the target cluster — e.g. a
	// dedicated apps namespace for foreign/dev repositories. Default: the
	// stage projectNamespace (root-namespace fallback).
	if entryNS, ok := repoConf["namespace"].(string); ok && entryNS != "" {
		projectNS = entryNS
	}

	app, err := renderTemplate("repo-application.yaml", map[string]string{
		"name":               stageName + "-" + repoName + "-bootstrap",
		"sync_wave":          "5",
		"stage":              stageName,
		"repo_name":          repoName,
		"project":            stageProject,
		"repo_url":           repoURL,
		"branch":             repoBranch,
		"path":               repoPath,
		"server":             server,
		"namespace":          projectNS,
		"metadata_namespace": metaNS,
	})
	applyClusterDestination(app, stageMeta)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" generate repo application: %v\n", err)
		return nil
	}
	applyAppSettings(app, map[string]interface{}{
		"application": map[string]interface{}{
			"prune":       false,
			"selfHeal":    true,
			"syncOptions": []interface{}{"ServerSideApply=true"},
		},
	}, nil)
	return app
}

// --- Stage rendering ---

// applyAppSettings adds finalizers, syncPolicy, syncOptions to Application CR
// based on app.yaml "application" section. defaultPruneOverride lets the caller
// pin a per-category prune default (e.g. namespaces → false); an explicit
// app.yaml "prune" always wins over it.
func applyAppSettings(app map[string]interface{}, appMeta map[string]interface{}, defaultPruneOverride *bool) {
	// Read "application" overrides from app.yaml
	appConf, _ := appMeta["application"].(map[string]interface{})

	// Finalizers
	finalizers := defaultFinalizers
	if f, ok := appConf["finalizers"].([]interface{}); ok {
		finalizers = toStringSlice(f)
	}
	if len(finalizers) > 0 {
		meta, _ := app["metadata"].(map[string]interface{})
		if meta != nil {
			meta["finalizers"] = finalizers
		}
	}

	// SyncPolicy
	prune := defaultPrune
	if defaultPruneOverride != nil {
		prune = *defaultPruneOverride
	}
	selfHeal := defaultSelfHeal
	syncOpts := defaultSyncOptions

	if v, ok := appConf["prune"].(bool); ok {
		prune = v
	}
	if v, ok := appConf["selfHeal"].(bool); ok {
		selfHeal = v
	}
	if v, ok := appConf["syncOptions"].([]interface{}); ok {
		syncOpts = toStringSlice(v)
	}

	spec, _ := app["spec"].(map[string]interface{})
	if spec != nil {
		spec["syncPolicy"] = map[string]interface{}{
			"automated": map[string]interface{}{
				"prune":    prune,
				"selfHeal": selfHeal,
			},
			"syncOptions": syncOpts,
		}
	}
}

func toStringSlice(v []interface{}) []string {
	result := make([]string, 0, len(v))
	for _, item := range v {
		if s, ok := item.(string); ok {
			result = append(result, s)
		}
	}
	return result
}

func renderStage(stageDir, appFilter string, fullRender bool, cliOverrides map[string]interface{}) {
	stageMeta := loadYAML(yamlPath(filepath.Join(stageDir, "main")))
	stageName := filepath.Base(stageDir)
	validateConfig(stageMeta)
	repoURL, _ := stageMeta["repoUrl"].(string)
	hubRepoURL := getCfgString("argocd", "root-repo-url")
	if hubRepoURL == "" {
		hubRepoURL = repoURL
	}
	branch, _ := stageMeta["branch"].(string)
	stageProject, _ := stageMeta["project"].(string)
	if stageProject == "" {
		stageProject = stageName
	}
	fmt.Printf("\nStage: %s\n", stageName)

	outputBase := filepath.Join(repoRoot, "rendered", stageName)
	argocdAppsDir := filepath.Join(repoRoot, "rendered", "argocd", "applications")

	appDirs := discoverApps(stageDir, appFilter)
	repoEntries := extractRepos(stageMeta)

	// Project — always rendered as static YAML (both modes)
	renderProject(stageDir, stageName, stageMeta)

	if fullRender {
		// FULL RENDER MODE
		// ... (project already rendered, add to activeApps below)
		type appResult struct {
			status string
			name   string
			meta   map[string]interface{}
		}
		var results []appResult

		if len(appDirs) > 0 {
			maxW := len(appDirs)
			if maxW > 4 {
				maxW = 4
			}
			sem := make(chan struct{}, maxW)
			var mu sync.Mutex
			var wg sync.WaitGroup
			for _, ad := range appDirs {
				ad := ad
				wg.Add(1)
				sem <- struct{}{}
				go func() {
					defer wg.Done()
					defer func() { <-sem }()
					status, name, meta := renderApp(stageDir, ad, outputBase, stageProject, cliOverrides)
					mu.Lock()
					results = append(results, appResult{status, name, meta})
					mu.Unlock()
				}()
			}
			wg.Wait()

			sort.Slice(results, func(i, j int) bool {
				return results[i].name < results[j].name
			})
			for _, r := range results {
				switch r.status {
				case "rendered":
					fmt.Printf("  "+green("Rendered")+" app: %s\n", r.name)
				case "skip":
					fmt.Printf("  "+yellow("SKIP")+" %s: no chart and no manifests/\n", r.name)
				case "error":
					fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" rendering %s\n", r.name)
				}
			}
		} else {
			fmt.Println("  No apps found, skipping app rendering")
		}

		// Generate Application YAMLs (directory source)
		fmt.Println("  Generating Applications...")
		activeApps := make(map[string]bool)
		for _, r := range results {
			if r.status == "rendered" && r.meta != nil {
				activeApps[r.name] = true
				path := "rendered/" + stageName + "/" + renderedAppsDir + "/" + r.name
				appYAML := generateAppApplication(r.meta, stageMeta, repoURL, branch, path)
				if appYAML != nil {
					writeYAML(filepath.Join(argocdAppsDir, stageName+"-"+r.name+".yaml"), appYAML)
				}
			}
		}

		// Repos
		activeRepos := renderRepos(stageName, stageMeta, repoEntries, argocdAppsDir, branch)

		// Cleanup stale rendered app dirs (--app must not delete siblings
		// that still exist in the stage)
		keepUnselectedApps(activeApps, stageDir, appFilter)
		renderedAppsPath := filepath.Join(outputBase, renderedAppsDir)
		if entries, err := os.ReadDir(renderedAppsPath); err == nil {
			for _, e := range entries {
				if e.IsDir() && !activeApps[e.Name()] {
					os.RemoveAll(filepath.Join(renderedAppsPath, e.Name()))
					fmt.Printf("  "+yellow("Removed")+": applications/%s\n", e.Name())
				}
			}
		}

		// Infrastructure (full-render mode)
		activeInfra := renderInfraFullRender(stageDir, outputBase, stageName, stageMeta, cliOverrides)
		for name := range activeInfra {
			activeApps[name] = true
		}

		// Cleanup stale Application YAMLs
		cleanupStaleApps(argocdAppsDir, stageName, activeApps, activeRepos)

	} else {
		// DEFAULT MODE (only Application CRs)
		if _, err := os.Stat(outputBase); err == nil {
			os.RemoveAll(outputBase)
			fmt.Printf("  "+yellow("Removed")+": rendered/%s/\n", stageName)
		}

		fmt.Println("  Generating Applications...")
		activeApps := make(map[string]bool)

		for _, ad := range appDirs {
			appMetaFile := loadYAML(yamlPath(filepath.Join(ad, "app")))
			instanceName := filepath.Base(ad)
			manifests := manifestYAMLFiles(ad)
			chartName, _ := appMetaFile["chartName"].(string)
			if chartName == "" && len(manifests) == 0 {
				fmt.Printf("  "+yellow("SKIP")+" %s: no chart and no manifests/\n", instanceName)
				continue
			}
			if chartName != "" {
				if _, err := os.Stat(filepath.Join(chartsDir, chartName)); os.IsNotExist(err) {
					fmt.Printf("  "+yellow("SKIP")+" %s: chart not found\n", instanceName)
					continue
				}
			}
			secretsFile := yamlPath(filepath.Join(ad, "secrets"))
			hasSOPS := false
			if _, err := os.Stat(secretsFile); err == nil {
				hasSOPS = true
			}
			if !hasSOPS && hasEncryptedManifest(manifests) {
				hasSOPS = true
			}
			// Chart-layer secrets (charts/<chart>/secrets*) require CMP
			// decryption — the app must become a sops-plugin Application.
			if !hasSOPS && chartName != "" && len(chartSecretFiles(filepath.Join(chartsDir, chartName))) > 0 {
				hasSOPS = true
			}
			namespace, _ := appMetaFile["namespace"].(string)
			project, _ := appMetaFile["project"].(string)
			if project == "" {
				project = stageProject
			}
			syncWave, _ := appMetaFile["syncWave"].(string)
			if syncWave == "" {
				syncWave = "10"
			}
			meta := map[string]interface{}{
				"instanceName":      instanceName,
				"chartName":         chartName,
				"namespace":         namespace,
				"project":           project,
				"stage":             stageName,
				"ignoreDifferences": appMetaFile["ignoreDifferences"],
				"hasSops":           hasSOPS,
				"hasManifests":      len(manifests) > 0,
				"syncWave":          syncWave,
				"application":       appMetaFile["application"],
			}
			activeApps[instanceName] = true

			appDirRel := "projects/" + stageName + "/apps/" + instanceName
			manifestsPath := appDirRel + "/manifests"
			var appYAML map[string]interface{}
			mode := ""
			switch {
			case hasSOPS:
				// The sops plugin covers the whole app: helm part with secret
				// values plus raw manifests (sops-generate.sh emits both).
				sopsPath := appDirRel
				if chartName == "" {
					// Raw-only: point straight at manifests/ — the CMP fallback
					// branch decrypts everything, no app.yaml in cwd.
					sopsPath = manifestsPath
				}
				appYAML = generateSOPSApplication(meta, stageMeta, repoURL, branch, sopsPath)
				mode = "sops"
			case chartName != "" && len(manifests) > 0:
				appYAML = generateMixedApplication(meta, stageMeta, repoURL, branch)
				mode = "helm+raw"
			case chartName != "":
				appYAML = generateAppApplicationHelm(meta, stageMeta, repoURL, branch)
				mode = "helm"
			default:
				appYAML = generateAppApplication(meta, stageMeta, repoURL, branch, manifestsPath)
				mode = "raw"
			}
			if appYAML != nil {
				writeYAML(filepath.Join(argocdAppsDir, stageName+"-"+instanceName+".yaml"), appYAML)
			}
			fmt.Printf("  "+green("Application")+": %s (%s)\n", instanceName, mode)
		}

		// Repos
		activeRepos := renderRepos(stageName, stageMeta, repoEntries, argocdAppsDir, branch)

		// Infrastructure (default mode)
		activeInfra := renderInfraDefaultMode(stageDir, stageName, stageMeta)
		for name := range activeInfra {
			activeApps[name] = true
		}

		// Cleanup stale Application YAMLs (--app must not delete siblings
		// that still exist in the stage)
		keepUnselectedApps(activeApps, stageDir, appFilter)
		cleanupStaleApps(argocdAppsDir, stageName, activeApps, activeRepos)
	}

	fmt.Printf("  Applications -> %s/\n", argocdAppsDir)
}

func renderRepos(stageName string, stageMeta map[string]interface{}, repoEntries []map[string]interface{}, argocdAppsDir, branch string) map[string]bool {
	activeRepos := make(map[string]bool)

	// The bootstrap name ALWAYS carries a digest of the entry's own data
	// (url|branch|path|namespace) — one entry or many, the name is derived
	// from content alone: stable under list reordering, and adding new
	// entries never renames already-generated bootstraps.
	for _, repoConf := range repoEntries {
		repoName, _ := repoConf["name"].(string)
		repoURL, _ := repoConf["url"].(string)
		if repoName == "" {
			repoName = filepath.Base(repoURL)
			ext := filepath.Ext(repoName)
			if ext != "" {
				repoName = strings.TrimSuffix(repoName, ext)
			}
		}
		eBranch, _ := repoConf["branch"].(string)
		ePath, _ := repoConf["path"].(string)
		eNS, _ := repoConf["namespace"].(string)
		sum := sha256.Sum256([]byte(strings.Join([]string{repoURL, eBranch, ePath, eNS}, "|")))
		repoName += "-" + hex.EncodeToString(sum[:4])

		if activeRepos[repoName] {
			fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" sourceRepos: duplicate entry for %s — entries must differ in url/branch/path/namespace\n", repoName)
			os.Exit(1)
		}
		activeRepos[repoName] = true
		repoApp := generateRepoApplication(stageName, stageMeta, repoConf, branch, repoName)
		if repoApp != nil {
			writeYAML(filepath.Join(argocdAppsDir, stageName+"-"+repoName+"-bootstrap.yaml"), repoApp)
		}
		fmt.Printf("  External repo: %s\n", repoName)
	}
	return activeRepos
}

// keepUnselectedApps protects apps not selected by --app from per-stage
// cleanup: a filtered render must not delete siblings that still exist in the
// stage — they are simply not rendered in this run. Without an --app filter
// this is a no-op and cleanup behaves as usual.
func keepUnselectedApps(activeApps map[string]bool, stageDir, appFilter string) {
	if appFilter == "" {
		return
	}
	for _, ad := range discoverApps(stageDir, "") {
		activeApps[filepath.Base(ad)] = true
	}
}

// prependChartValuesFiles inserts the chart's values-*.yaml|yml extras into
// helm.valueFiles right after the chart's base values.yaml — the chart layer
// sits above chart defaults and below app values. Paths are basenames, as
// ArgoCD resolves helm valueFiles relative to the chart path. Applies to the
// single source or the first source of a multi-source Application.
func prependChartValuesFiles(app map[string]interface{}, chartDir string) {
	extras := chartValuesExtras(chartDir)
	if len(extras) == 0 {
		return
	}
	spec, _ := app["spec"].(map[string]interface{})
	if spec == nil {
		return
	}
	var helm map[string]interface{}
	if sources, ok := spec["sources"].([]interface{}); ok && len(sources) > 0 {
		src, _ := sources[0].(map[string]interface{})
		helm, _ = src["helm"].(map[string]interface{})
	} else if source, ok := spec["source"].(map[string]interface{}); ok {
		helm, _ = source["helm"].(map[string]interface{})
	}
	if helm == nil {
		return
	}
	vf, _ := helm["valueFiles"].([]interface{})
	if len(vf) == 0 {
		return
	}
	newVf := make([]interface{}, 0, len(vf)+len(extras))
	newVf = append(newVf, vf[0])
	for _, f := range extras {
		newVf = append(newVf, filepath.Base(f))
	}
	newVf = append(newVf, vf[1:]...)
	helm["valueFiles"] = newVf
}

func cleanupStaleApps(argocdAppsDir, stageName string, activeApps, activeRepos map[string]bool) {
	entries, err := os.ReadDir(argocdAppsDir)
	if err != nil {
		return
	}
	keep := make(map[string]bool)
	for name := range activeApps {
		keep[stageName+"-"+name] = true
	}
	for name := range activeRepos {
		keep[stageName+"-"+name+"-bootstrap"] = true
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), stageName+"-") || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		stem := strings.TrimSuffix(e.Name(), ".yaml")
		if !keep[stem] {
			os.Remove(filepath.Join(argocdAppsDir, e.Name()))
			fmt.Printf("  "+yellow("Removed")+": applications/%s\n", e.Name())
		}
	}
}

// --- Init ---

func cmdInit(stageName string) {
	fmt.Println("Initializing GitOps repository structure...")
	initData, err := embeddedFS.ReadFile("templates/init-repository.yaml")
	if err != nil {
		fmt.Fprintf(os.Stderr, redErr("ERROR")+": init template not found: %v\n", err)
		os.Exit(1)
	}
	var initTemplate map[string]interface{}
	if err := yaml.Unmarshal(initData, &initTemplate); err != nil {
		fmt.Fprintf(os.Stderr, redErr("ERROR")+": parse init template: %v\n", err)
		os.Exit(1)
	}

	rootDirs, _ := initTemplate["rootDirectories"].([]interface{})
	for _, d := range rootDirs {
		dir, _ := d.(string)
		if dir == "" {
			continue
		}
		path := filepath.Join(repoRoot, dir)
		if _, err := os.Stat(path); err == nil {
			rel, _ := filepath.Rel(repoRoot, path)
			fmt.Printf("  Exists: %s/\n", rel)
			continue
		}
		os.MkdirAll(path, 0755)
		rel, _ := filepath.Rel(repoRoot, path)
		fmt.Printf("  "+green("Created")+": %s/\n", rel)
	}

	gitignorePath := filepath.Join(repoRoot, ".gitignore")
	if _, err := os.Stat(gitignorePath); err == nil {
		rel, _ := filepath.Rel(repoRoot, gitignorePath)
		fmt.Printf("  Exists: %s\n", rel)
	} else {
		gitignore, _ := initTemplate["gitignore"].(string)
		if err := os.WriteFile(gitignorePath, []byte(gitignore), 0644); err != nil {
			fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" write .gitignore: %v\n", err)
		}
		rel, _ := filepath.Rel(repoRoot, gitignorePath)
		fmt.Printf("  "+green("Created")+": %s\n", rel)
	}

	// Always create example stage
	stagesToCreate := []string{"example"}
	if stageName != "" && stageName != "example" {
		stagesToCreate = append(stagesToCreate, stageName)
	}
	for _, s := range stagesToCreate {
		createStage(initTemplate, s)
	}

	fmt.Println("\n" + green("Done.") + " Next steps:")
	steps, _ := initTemplate["nextSteps"].([]interface{})
	for i, s := range steps {
		step, _ := s.(string)
		step = strings.ReplaceAll(step, "{stage}", "example")
		fmt.Printf("  %d. %s\n", i+1, step)
	}
}

// cmdInitConfig creates projects/root-project.yaml. Returns true if the file was
// created (or actionable), false if it already existed or could not be written.
// It never calls os.Exit so it can be composed into an init flow.
func cmdInitConfig() bool {
	fmt.Println("Creating projects/root-project.yaml...")
	configPath := filepath.Join(repoRoot, "projects", "root-project.yaml")
	if _, err := os.Stat(configPath); err == nil {
		rel, _ := filepath.Rel(repoRoot, configPath)
		fmt.Fprintf(os.Stderr, "  Already exists: %s\n", rel)
		return false
	}
	if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
		fmt.Fprintf(os.Stderr, "  ERROR: %v\n", err)
		return false
	}
	configExample := map[string]interface{}{
		"argocd": map[string]interface{}{
			"root-namespace": "argocd-system",
			"root-project":   "default",
			"root-repo-url":  "https://git.example.com/org/gitops.git",
		},
	}
	if err := writeYAML(configPath, configExample); err != nil {
		fmt.Fprintf(os.Stderr, "  ERROR: %v\n", err)
		return false
	}
	rel, _ := filepath.Rel(repoRoot, configPath)
	fmt.Printf("  "+green("Created")+": %s\n", rel)
	fmt.Printf("  --> Edit with your ArgoCD settings\n")
	return true
}

func createStage(initTemplate map[string]interface{}, stageName string) {
	stageTpl, _ := initTemplate["stage"].(map[string]interface{})
	stageDir := filepath.Join(repoRoot, "projects", stageName)
	fmt.Printf("\nStage: %s\n", stageName)

	dirs, _ := stageTpl["directories"].([]interface{})
	for _, d := range dirs {
		dir, _ := d.(string)
		if dir == "" {
			continue
		}
		path := filepath.Join(stageDir, dir)
		if _, err := os.Stat(path); err == nil {
			rel, _ := filepath.Rel(repoRoot, path)
			fmt.Printf("  Exists: %s/\n", rel)
			continue
		}
		os.MkdirAll(path, 0755)
		rel, _ := filepath.Rel(repoRoot, path)
		fmt.Printf("  "+green("Created")+": %s/\n", rel)
	}

	stageFile := yamlPath(filepath.Join(stageDir, "main"))
	if _, err := os.Stat(stageFile); err == nil {
		rel, _ := filepath.Rel(repoRoot, stageFile)
		fmt.Printf("  Exists: %s\n", rel)
	} else {
		stageYAML, _ := stageTpl["stageYaml"].(map[string]interface{})
		if stageYAML != nil {
			writeYAML(stageFile, stageYAML)
			rel, _ := filepath.Rel(repoRoot, stageFile)
			fmt.Printf("  "+green("Created")+": %s\n", rel)
			fmt.Printf("  --> Edit %s with your repo URL\n", rel)
		}
	}
}

// --- Encrypt/Decrypt ---

func collectYAMLFiles(root string) []string {
	var files []string
	absRoot, err := filepath.Abs(root)
	if err != nil {
		absRoot = root
	}
	info, err := os.Stat(root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %s is not a valid file or directory\n", root)
		os.Exit(1)
	}
	if !info.IsDir() {
		return []string{absRoot}
	}
	filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml") {
			files = append(files, path)
		}
		return nil
	})
	sort.Strings(files)
	return files
}

// isSecretsFile reports whether a file is a secrets file eligible for SOPS
// encryption/decryption. Only files whose basename starts with "secrets" are
// considered, so encrypting an app directory never touches app.yaml/values.yaml
// (which render reads as plain metadata) or the .sops.yaml rules file itself.
// Multiple secrets files per directory are supported (secrets.yaml, secrets-db.yml, ...).
func isSecretsFile(path string) bool {
	base := filepath.Base(path)
	if !strings.HasPrefix(base, "secrets") {
		return false
	}
	if base == ".sops.yaml" || base == ".sops.yml" {
		return false
	}
	ext := filepath.Ext(base)
	return ext == ".yaml" || ext == ".yml"
}

func cmdEncrypt(path string) {
	files := collectYAMLFiles(path)
	found := false
	for _, f := range files {
		if !isSecretsFile(f) {
			continue
		}
		found = true
		rel, _ := filepath.Rel(repoRoot, f)
		if isSOPSEncrypted(f) {
			fmt.Printf("  "+yellow("Skip")+" (already encrypted): %s\n", rel)
			continue
		}
		cmd := exec.Command("sops", "-e", "-i", "--input-type", "yaml", "--output-type", "yaml", f)
		out, err := cmd.CombinedOutput()
		if err != nil {
			fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" %s: %s\n", rel, strings.TrimSpace(string(out)))
			continue
		}
		fmt.Printf("  "+green("Encrypted")+": %s\n", rel)
	}
	if !found {
		fmt.Println("  No secrets* files found")
	}
}

func cmdDecrypt(path string) {
	files := collectYAMLFiles(path)
	found := false
	for _, f := range files {
		if !isSecretsFile(f) {
			continue
		}
		found = true
		rel, _ := filepath.Rel(repoRoot, f)
		if !isSOPSEncrypted(f) {
			fmt.Printf("  "+yellow("Skip")+" (not encrypted): %s\n", rel)
			continue
		}
		cmd := exec.Command("sops", "-d", "-i", "--input-type", "yaml", "--output-type", "yaml", f)
		out, err := cmd.CombinedOutput()
		if err != nil {
			fmt.Fprintf(os.Stderr, "  "+redErr("ERROR")+" %s: %s\n", rel, strings.TrimSpace(string(out)))
			continue
		}
		fmt.Printf("  "+green("Decrypted")+": %s\n", rel)
	}
	if !found {
		fmt.Println("  No secrets* files found")
	}
}

// --- CLI overrides (--set key=value) ---

func parseSetArgs(setFlags []string) map[string]interface{} {
	result := make(map[string]interface{})
	for _, s := range setFlags {
		parts := strings.SplitN(s, "=", 2)
		if len(parts) != 2 {
			fmt.Fprintf(os.Stderr, "  ERROR: invalid --set format: %s (expected key=value)\n", s)
			continue
		}
		keys := strings.Split(parts[0], ".")
		value := parseScalar(parts[1])
		setNestedValue(result, keys, value)
	}
	return result
}

func parseScalar(s string) interface{} {
	if s == "true" {
		return true
	}
	if s == "false" {
		return false
	}
	if s == "null" || s == "~" {
		return nil
	}
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f
	}
	return s
}

func setNestedValue(m map[string]interface{}, keys []string, value interface{}) {
	for i := 0; i < len(keys)-1; i++ {
		next, ok := m[keys[i]].(map[string]interface{})
		if !ok {
			next = make(map[string]interface{})
			m[keys[i]] = next
		}
		m = next
	}
	m[keys[len(keys)-1]] = value
}

// applyClusterDestination switches an Application's destination to the
// ArgoCD-registered cluster name (main.yaml clusterName). ArgoCD forbids
// server and name together, so server is dropped from the destination.
// clusterName wins over server for ALL destinations (Applications and
// AppProject); an empty clusterName is a no-op (server-based as before).
func applyClusterDestination(app map[string]interface{}, stageMeta map[string]interface{}) {
	name, _ := stageMeta["clusterName"].(string)
	if name == "" || app == nil {
		return
	}
	spec, _ := app["spec"].(map[string]interface{})
	if spec == nil {
		return
	}
	dest, _ := spec["destination"].(map[string]interface{})
	if dest == nil {
		return
	}
	dest["name"] = name
	delete(dest, "server")
}

// --- Helpers ---

func removeNestedKey(m map[string]interface{}, keys ...string) {
	for i := 0; i < len(keys)-1; i++ {
		v, ok := m[keys[i]].(map[string]interface{})
		if !ok {
			return
		}
		m = v
	}
	delete(m, keys[len(keys)-1])
}

func setNestedKey(m map[string]interface{}, value interface{}, keys ...string) {
	for i := 0; i < len(keys)-1; i++ {
		v, ok := m[keys[i]].(map[string]interface{})
		if !ok {
			v = make(map[string]interface{})
			m[keys[i]] = v
		}
		m = v
	}
	m[keys[len(keys)-1]] = value
}

// setAppAnnotation writes an annotation into an Application's metadata,
// creating the annotations map when the template did not render one.
func setAppAnnotation(app map[string]interface{}, key, value string) {
	meta, _ := app["metadata"].(map[string]interface{})
	if meta == nil {
		meta = make(map[string]interface{})
		app["metadata"] = meta
	}
	ann, _ := meta["annotations"].(map[string]interface{})
	if ann == nil {
		ann = make(map[string]interface{})
		meta["annotations"] = ann
	}
	ann[key] = value
}

// --- Main ---

func main() {
	var (
		stage      string
		app        string
		fullRender bool
		encrypt    string
		decrypt    string
		clean      bool
		setArgs    multiString
	)

	// Pre-scan args for init-related flags (--init, --init-config, --stage)
	// before flag.Parse. --init consumes a positional stage OR pairs with the
	// standard --stage flag. All actions run AFTER the full scan so that
	// combinations like `--init --init-config --stage X` work.
	wantInit := false
	wantInitConfig := false
	initStage := ""
	flagStage := ""
	filteredArgs := make([]string, 0, len(os.Args))
	filteredArgs = append(filteredArgs, os.Args[0])
	skipNext := false
	for i := 1; i < len(os.Args); i++ {
		if skipNext {
			skipNext = false
			continue
		}
		switch os.Args[i] {
		case "--init":
			wantInit = true
			if i+1 < len(os.Args) && !strings.HasPrefix(os.Args[i+1], "-") {
				initStage = os.Args[i+1]
				skipNext = true
			}
			continue
		case "--init-config":
			wantInitConfig = true
			continue
		case "--stage":
			if i+1 < len(os.Args) && !strings.HasPrefix(os.Args[i+1], "-") {
				flagStage = os.Args[i+1]
				skipNext = true
			}
			continue
		}
		filteredArgs = append(filteredArgs, os.Args[i])
	}

	// Resolve init flow first so it never falls through to rendering.
	if wantInit || wantInitConfig {
		if wantInitConfig {
			created := cmdInitConfig()
			// When invoked standalone (without --init), exit after config creation
			// to preserve prior behavior.
			if !wantInit {
				if !created {
					os.Exit(1)
				}
				return
			}
		}
		if wantInit {
			stage := initStage
			if stage == "" {
				stage = flagStage
			}
			cmdInit(stage)
			return
		}
	}

	flagSet := newFlagSet("argocd-render")
	showVersion := flagSet.Bool("version", false, "Print version and exit")
	flagSet.StringVar(&stage, "stage", "", "Render only specified stage")
	flagSet.StringVar(&app, "app", "", "Render only specified app")
	flagSet.BoolVar(&debugMode, "debug", false, "Enable helm debug mode")
	flagSet.BoolVar(&fullRender, "full-render", false, "Full render Helm charts to raw YAML")
	flagSet.StringVar(&encrypt, "encrypt", "", "Encrypt YAML file or directory via SOPS")
	flagSet.StringVar(&decrypt, "decrypt", "", "Decrypt SOPS file or directory")
	flagSet.BoolVar(&clean, "clean", false, "Remove helm dependency artifacts and render cache, then exit")
	flagSet.Var(&setArgs, "set", "Set helm values (key=value, can be repeated)")
	flagSet.Parse(filteredArgs[1:])

	if *showVersion {
		fmt.Printf("argocd-render %s\n", appVersion)
		return
	}

	if debugMode {
		_ = debugMode
	}

	if clean {
		cmdClean()
		return
	}

	if encrypt != "" {
		cmdEncrypt(encrypt)
		return
	}

	if decrypt != "" {
		cmdDecrypt(decrypt)
		return
	}

	cliOverrides := parseSetArgs(setArgs)

	stages := discoverStages(stage)
	if len(stages) == 0 {
		fmt.Println("No stages found.")
		os.Exit(1)
	}

	if fullRender {
		fmt.Println("Phase 1: Preparing dependencies")
		chartDirs := collectChartDirs(app)
		if !prepareDeps(chartDirs) {
			os.Exit(1)
		}
	}

	fmt.Printf("\nPhase 2: Rendering %d stage(s)\n", len(stages))
	for _, stageDir := range stages {
		renderStage(stageDir, app, fullRender, cliOverrides)
	}

	// Cleanup artifacts of stages that no longer exist in projects/ — runs on
	// every render, any mode, with or without --stage filter: the keep-set is
	// derived from the repo itself, so a removed stage has only orphans left.
	activeStageNames := make(map[string]bool)
	for _, stageDir := range discoverStages("") {
		activeStageNames[filepath.Base(stageDir)] = true
	}
	cleanupStaleStages(activeStageNames)

	fmt.Println("\n" + green("Done."))
}

// cleanupStaleStages removes rendered artifacts of stages that no longer exist
// in projects/: Application YAMLs (including <stage>-<repo>-bootstrap), the
// AppProject file and the rendered/<stage>/ tree. Safe to run on every render:
// the keep-set is the list of stage directories present in the repo, so only
// true orphans are removed — a stage that still exists is never touched.
func cleanupStaleStages(activeStages map[string]bool) {
	renderedDir := filepath.Join(repoRoot, "rendered")

	// 1. rendered/<stage>/ trees (skip the shared rendered/argocd/)
	if entries, err := os.ReadDir(renderedDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() || e.Name() == "argocd" {
				continue
			}
			if !activeStages[e.Name()] {
				os.RemoveAll(filepath.Join(renderedDir, e.Name()))
				fmt.Printf("  "+yellow("Removed")+": rendered/%s/\n", e.Name())
			}
		}
	}

	// 2. Application YAMLs whose stage prefix is gone
	appsDir := filepath.Join(renderedDir, "argocd", "applications")
	if entries, err := os.ReadDir(appsDir); err == nil {
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".yaml") {
				continue
			}
			matched := false
			for s := range activeStages {
				if strings.HasPrefix(e.Name(), s+"-") {
					matched = true
					break
				}
			}
			if !matched {
				os.Remove(filepath.Join(appsDir, e.Name()))
				fmt.Printf("  "+yellow("Removed")+": applications/%s\n", e.Name())
			}
		}
	}

	// 3. AppProject files of gone stages (the root-project stage never gets one)
	projectsDir := filepath.Join(renderedDir, "argocd", "projects")
	if entries, err := os.ReadDir(projectsDir); err == nil {
		rootProject := getCfgString("argocd", "root-project")
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".yaml") {
				continue
			}
			stageName := strings.TrimSuffix(e.Name(), ".yaml")
			if !activeStages[stageName] || (rootProject != "" && stageName == rootProject) {
				os.Remove(filepath.Join(projectsDir, e.Name()))
				fmt.Printf("  "+yellow("Removed")+": projects/%s\n", e.Name())
			}
		}
	}
}

// multiString implements flag.Value for repeated --set flags
type multiString []string

func (m *multiString) String() string { return strings.Join(*m, ", ") }
func (m *multiString) Set(val string) error {
	*m = append(*m, val)
	return nil
}

// newFlagSet creates a flag.FlagSet with custom usage
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "argocd-render %s — GitOps Render Tool\n\n", appVersion)
		fmt.Fprintf(os.Stderr, "Usage: %s [options]\n\n", name)
		fmt.Fprintf(os.Stderr, "Options:\n")
		fs.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nExamples:\n")
		fmt.Fprintf(os.Stderr, "  %s                                    Render all stages\n", name)
		fmt.Fprintf(os.Stderr, "  %s --stage test                       Render only stage test\n", name)
		fmt.Fprintf(os.Stderr, "  %s --stage test --app grafana         Render specific app\n", name)
		fmt.Fprintf(os.Stderr, "  %s --init                             Create directory structure\n", name)
		fmt.Fprintf(os.Stderr, "  %s --init test                        Create stage test\n", name)
		fmt.Fprintf(os.Stderr, "  %s --init --stage test                Create stage test (--stage form)\n", name)
		fmt.Fprintf(os.Stderr, "  %s --init --init-config --stage test  Create config + stage test\n", name)
		fmt.Fprintf(os.Stderr, "  %s --init-config                      Create projects/root-project.yaml\n", name)
		fmt.Fprintf(os.Stderr, "  %s --full-render                      Full render to raw YAML\n", name)
		fmt.Fprintf(os.Stderr, "  %s --set image.tag=v1.0 --set replicas=3\n", name)
		fmt.Fprintf(os.Stderr, "  %s --encrypt projects/<stage>/apps/<app>  Encrypt secrets* files (SOPS/age)\n", name)
		fmt.Fprintf(os.Stderr, "  %s --decrypt projects/<stage>/apps/<app>  Decrypt secrets* files\n", name)
		fmt.Fprintf(os.Stderr, "  %s --clean                            Remove helm dep artifacts and render cache\n", name)
	}
	return fs
}
