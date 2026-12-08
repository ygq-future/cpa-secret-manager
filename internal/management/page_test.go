package management

import (
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"cpa-secret-manager/internal/version"
)

var (
	styleBlockPattern       = regexp.MustCompile(`(?s)<style>(.*?)</style>`)
	scriptBlockPattern      = regexp.MustCompile(`(?s)<script>(.*?)</script>`)
	bodyMarkupPattern       = regexp.MustCompile(`(?s)<body>(.*?)<script>`)
	inlineStyleAssign       = regexp.MustCompile(`\.style\.[A-Za-z-]+\s*=`)
	colorLiteralPattern     = regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b|rgba?\([^)]*\)`)
	tokenDeclarationPattern = regexp.MustCompile(`^\s*--[a-z0-9-]+\s*:`)
	refreshSpinnerPattern   = regexp.MustCompile(`(?s)<button id="refresh-button".*?<span class="spinner"`)
	retentionSavePattern    = regexp.MustCompile(`(?s)<button id="settings-retention-save"[^>]*disabled[^>]*>.*?<span class="spinner"`)
	sharedTagMetricsPattern = regexp.MustCompile(`(?s)\.badge-remark,\s*\.badge-quota,\s*\.badge-reset,\s*\.badge-models \{(.*?)\}`)
	rootBlockPattern        = regexp.MustCompile(`(?s):root\s*\{(.*?)\}`)
	whiteBlockPattern       = regexp.MustCompile(`(?s)\[data-theme='white'\]\s*\{(.*?)\}`)
	darkBlockPattern        = regexp.MustCompile(`(?s)\[data-theme='dark'\]\s*\{(.*?)\}`)
	mediaDarkBlockPattern   = regexp.MustCompile(`(?s)@media \(prefers-color-scheme: dark\)\s*\{\s*:root[^{]*\{([^{}]*)\}`)
	tokenPattern            = regexp.MustCompile(`(--[a-z0-9-]+)\s*:`)
	tokenValuePattern       = regexp.MustCompile(`(--[a-z0-9-]+)\s*:\s*([^;]+);`)
	referencePattern        = regexp.MustCompile(`var\(\s*(--[a-z0-9-]+)`)
	hostVarPattern          = regexp.MustCompile(`'(--[a-z0-9-]+)'`)
	translationPattern      = regexp.MustCompile(`data-i18n[a-z-]*="([^"]+)"`)
	callPattern             = regexp.MustCompile(`\btf?\('([a-z0-9_.]+)'`)
	domIdPattern            = regexp.MustCompile(`byId\('([^']+)'\)`)
	bindingPattern          = regexp.MustCompile(`bind(?:Click|Submit|Backdrop)\('([^']+)'`)
	markupIDPattern         = regexp.MustCompile(`id="([^"]+)"`)
	inlineHandler           = regexp.MustCompile(`\son[a-z]+\s*=\s*"`)
	remoteURLPattern        = regexp.MustCompile(`https?://`)
)

func extractPageStyle(t *testing.T) string {
	t.Helper()
	match := styleBlockPattern.FindStringSubmatch(PageHTML)
	if match == nil {
		t.Fatal("page has no <style> block")
	}
	return match[1]
}

func extractPageScript(t *testing.T) string {
	t.Helper()
	match := scriptBlockPattern.FindStringSubmatch(PageHTML)
	if match == nil {
		t.Fatal("page has no <script> block")
	}
	return match[1]
}

// extractBodyMarkup returns the markup between <body> and the single <script>
// block: the DOM the browser actually parses, without CSS or JS comments.
func extractBodyMarkup(t *testing.T) string {
	t.Helper()
	match := bodyMarkupPattern.FindStringSubmatch(PageHTML)
	if match == nil {
		t.Fatal("page has no body markup block")
	}
	return match[1]
}

func extractTokens(t *testing.T, pattern *regexp.Regexp, source string, label string) []string {
	t.Helper()
	match := pattern.FindStringSubmatch(source)
	if match == nil {
		t.Fatalf("page has no %s block", label)
	}
	seen := map[string]bool{}
	var names []string
	for _, token := range tokenPattern.FindAllStringSubmatch(match[1], -1) {
		if seen[token[1]] {
			continue
		}
		seen[token[1]] = true
		names = append(names, token[1])
	}
	sort.Strings(names)
	return names
}

// extractTokenValues maps every custom property declared in one palette block to
// its literal value, which lets the contrast guard read the real colours instead
// of restating them.
func extractTokenValues(t *testing.T, pattern *regexp.Regexp, source string, label string) map[string]string {
	t.Helper()
	match := pattern.FindStringSubmatch(source)
	if match == nil {
		t.Fatalf("page has no %s block", label)
	}
	values := map[string]string{}
	for _, token := range tokenValuePattern.FindAllStringSubmatch(match[1], -1) {
		values[token[1]] = strings.TrimSpace(token[2])
	}
	return values
}

func parseHexColor(t *testing.T, value string, label string, token string) [3]float64 {
	t.Helper()
	if len(value) != 7 || value[0] != '#' {
		t.Fatalf("%s: %s = %q, want a #rrggbb literal so its contrast is measurable", label, token, value)
	}
	var channels [3]float64
	for index := range channels {
		parsed, err := strconv.ParseUint(value[1+index*2:3+index*2], 16, 8)
		if err != nil {
			t.Fatalf("%s: %s = %q is not a hex colour: %v", label, token, value, err)
		}
		channels[index] = float64(parsed) / 255
	}
	return channels
}

func linearChannel(channel float64) float64 {
	if channel <= 0.03928 {
		return channel / 12.92
	}
	return math.Pow((channel+0.055)/1.055, 2.4)
}

// contrastRatio returns the WCAG 2.1 ratio between two sRGB colours.
func contrastRatio(first [3]float64, second [3]float64) float64 {
	luminance := func(rgb [3]float64) float64 {
		return 0.2126*linearChannel(rgb[0]) + 0.7152*linearChannel(rgb[1]) + 0.0722*linearChannel(rgb[2])
	}
	high, low := luminance(first), luminance(second)
	if high < low {
		high, low = low, high
	}
	return (high + 0.05) / (low + 0.05)
}

func TestPage_ServesEmbeddedMarkup(t *testing.T) {
	handler := NewHandler(&stubBackend{})

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v0/resource/plugins/"+PluginID+PathPage, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if contentType := recorder.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/html") {
		t.Fatalf("content type = %q, want text/html", contentType)
	}
	body := recorder.Body.String()
	if !strings.HasPrefix(body, "<!DOCTYPE html>") {
		t.Fatal("page does not start with a doctype")
	}
	if strings.Count(body, "<script>") != 1 || strings.Count(body, "</script>") != 1 {
		t.Fatalf("page has %d script blocks, want exactly 1", strings.Count(body, "<script>"))
	}
	if !strings.Contains(body, "v"+version.PluginVersion) {
		t.Fatalf("page is missing the version badge for %s", version.PluginVersion)
	}

	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, PathPage, nil))
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST page status = %d, want 405", recorder.Code)
	}
}

// TestPage_HasNoRemoteResources keeps the page offline-capable and avoids
// leaking navigation to third parties.
func TestPage_HasNoRemoteResources(t *testing.T) {
	stripped := strings.ReplaceAll(PageHTML, "https://github.com/ygq-future/cpa-secret-manager", "")
	// The SVG namespace is an XML identifier handed to createElementNS, never a
	// fetch target; the page ships its own <style> and <script>.
	stripped = strings.ReplaceAll(stripped, "http://www.w3.org/2000/svg", "")
	stripped = strings.ReplaceAll(stripped, "http://www.w3.org/1999/xlink", "")
	if matches := remoteURLPattern.FindAllString(stripped, -1); len(matches) > 0 {
		t.Fatalf("page references remote resources: %v", matches)
	}
}

func TestPage_HasNoInlineHandlers(t *testing.T) {
	if matches := inlineHandler.FindAllString(PageHTML, -1); len(matches) > 0 {
		t.Fatalf("page uses inline event handlers %v; bind events from the single script scope instead", matches)
	}
}

// TestPageThemeTokensAreComplete keeps the three theme blocks in lockstep so a
// host theme switch never leaves an undefined variable behind.
func TestPageThemeTokensAreComplete(t *testing.T) {
	style := extractPageStyle(t)
	rootTokens := extractTokens(t, rootBlockPattern, style, ":root")
	if len(rootTokens) < 20 {
		t.Fatalf("only %d tokens declared in :root; the CPA theme surface looks truncated", len(rootTokens))
	}

	for label, pattern := range map[string]*regexp.Regexp{
		"white": whiteBlockPattern,
		"dark":  darkBlockPattern,
	} {
		blockTokens := extractTokens(t, pattern, style, label)
		declared := map[string]bool{}
		for _, name := range blockTokens {
			declared[name] = true
		}
		for _, name := range rootTokens {
			if !declared[name] {
				t.Fatalf("token %s is declared in :root but missing from the %s theme block", name, label)
			}
		}
	}
}

// TestPageCalendarSelectionStaysLegible guards the readability of the two chosen
// days: their fill carries white numerals at 12.5px, so every palette has to
// clear the WCAG AA text ratio. The accent's own lightness sat at 3.7:1, which
// left the numerals looking washed out instead of selected.
func TestPageCalendarSelectionStaysLegible(t *testing.T) {
	style := extractPageStyle(t)
	palettes := []struct {
		label   string
		pattern *regexp.Regexp
	}{
		{label: ":root", pattern: rootBlockPattern},
		{label: "media dark", pattern: mediaDarkBlockPattern},
		{label: "white", pattern: whiteBlockPattern},
		{label: "dark", pattern: darkBlockPattern},
	}
	for _, palette := range palettes {
		values := extractTokenValues(t, palette.pattern, style, palette.label)
		fill := parseHexColor(t, values["--calendar-edge-bg"], palette.label, "--calendar-edge-bg")
		ink := parseHexColor(t, values["--on-accent"], palette.label, "--on-accent")
		if ratio := contrastRatio(fill, ink); ratio < 4.5 {
			t.Fatalf("%s: selected day text contrast is %.2f:1, want at least 4.5:1", palette.label, ratio)
		}
	}
}

// TestPage_ReferencedVariablesAreDefined keeps the stylesheet free of undefined
// token references.
func TestPage_ReferencedVariablesAreDefined(t *testing.T) {
	style := extractPageStyle(t)
	defined := map[string]bool{}
	for _, name := range extractTokens(t, rootBlockPattern, style, ":root") {
		defined[name] = true
	}
	for _, reference := range referencePattern.FindAllStringSubmatch(style, -1) {
		if !defined[reference[1]] {
			t.Fatalf("style references undefined variable %s", reference[1])
		}
	}
}

// TestPage_RulesUseTokensOnly enforces the palette contract from ADR-0003: a
// colour literal may only appear in a custom-property declaration, never inside
// a rule, so a host theme can repaint every surface and a component cannot fork
// the palette by accident.
func TestPage_RulesUseTokensOnly(t *testing.T) {
	for index, line := range strings.Split(extractPageStyle(t), "\n") {
		if !colorLiteralPattern.MatchString(line) || tokenDeclarationPattern.MatchString(line) {
			continue
		}
		t.Fatalf("style line %d hardcodes a colour (%s); declare a token instead", index+1, strings.TrimSpace(line))
	}
}

func TestPage_HostThemeVariablesMatchTokens(t *testing.T) {
	script := extractPageScript(t)
	match := regexp.MustCompile(`(?s)HOST_THEME_VARIABLES = \[(.*?)\];`).FindStringSubmatch(script)
	if match == nil {
		t.Fatal("page script does not declare HOST_THEME_VARIABLES")
	}

	declared := map[string]bool{}
	for _, name := range extractTokens(t, rootBlockPattern, extractPageStyle(t), ":root") {
		declared[name] = true
	}
	mirrored := hostVarPattern.FindAllStringSubmatch(match[1], -1)
	if len(mirrored) == 0 {
		t.Fatal("HOST_THEME_VARIABLES is empty")
	}
	for _, item := range mirrored {
		if !declared[item[1]] {
			t.Fatalf("host theme variable %s is copied but never declared as a token", item[1])
		}
	}
}

func TestPage_TranslationsAreComplete(t *testing.T) {
	script := extractPageScript(t)
	dictionaries := extractDictionaries(t, script)
	if len(dictionaries) != 2 {
		t.Fatalf("found %d dictionaries, want 2", len(dictionaries))
	}

	languages := make([]string, 0, len(dictionaries))
	for language := range dictionaries {
		languages = append(languages, language)
	}
	sort.Strings(languages)

	used := map[string]bool{}
	for _, key := range translationPattern.FindAllStringSubmatch(PageHTML, -1) {
		used[key[1]] = true
	}
	for _, key := range callPattern.FindAllStringSubmatch(script, -1) {
		used[key[1]] = true
	}
	if len(used) < 30 {
		t.Fatalf("only %d translation keys detected; the page translation scan looks broken", len(used))
	}

	for _, language := range languages {
		if len(dictionaries[language]) < 40 {
			t.Fatalf("dictionary %s has only %d keys; the dictionary scan looks broken", language, len(dictionaries[language]))
		}
		for key := range used {
			if !dictionaries[language][key] {
				t.Fatalf("translation key %q is missing from %s", key, language)
			}
		}
	}

	reference := dictionaries[languages[0]]
	for _, language := range languages[1:] {
		for key := range dictionaries[language] {
			if !reference[key] {
				t.Fatalf("translation key %q exists in %s but not in %s", key, language, languages[0])
			}
		}
		for key := range reference {
			if !dictionaries[language][key] {
				t.Fatalf("translation key %q exists in %s but not in %s", key, languages[0], language)
			}
		}
	}
}

func TestPage_DomReferencesResolve(t *testing.T) {
	present := map[string]bool{}
	for _, id := range markupIDPattern.FindAllStringSubmatch(PageHTML, -1) {
		present[id[1]] = true
	}

	script := extractPageScript(t)
	references := domIdPattern.FindAllStringSubmatch(script, -1)
	bindings := bindingPattern.FindAllStringSubmatch(script, -1)
	if len(references)+len(bindings) < 15 {
		t.Fatalf("only %d DOM lookups detected; the reference scan looks broken", len(references)+len(bindings))
	}
	for _, reference := range references {
		if !present[reference[1]] {
			t.Fatalf("script reads #%s but the page declares no such element", reference[1])
		}
	}
	for _, reference := range bindings {
		if !present[reference[1]] {
			t.Fatalf("script binds #%s but the page declares no such element", reference[1])
		}
	}
}

// TestPage_UsesHostManagementAPI pins the wiring to the host contract: keys are
// owned by the host management API, metadata by the plugin routes.
func TestPage_UsesHostManagementAPI(t *testing.T) {
	for _, fragment := range []string{
		"'/v0/management'",
		"KEYS_PATH",
		"RESOLVE_PATH",
		"REMARKS_PATH",
		"EXPIRY_PATH",
		"GENERATE_PATH",
		"Authorization",
		"X-Management-Key",
		"cli-proxy-auth",
		"enc::v1::",
		"cli-proxy-theme",
	} {
		if !strings.Contains(PageHTML, fragment) {
			t.Fatalf("page is missing %q", fragment)
		}
	}
}

func TestPage_JavaScriptSyntax(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is unavailable; skipping the JavaScript syntax gate")
	}

	scriptPath := filepath.Join(t.TempDir(), "page.js")
	if err := os.WriteFile(scriptPath, []byte(extractPageScript(t)), 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}
	if output, err := exec.Command(nodePath, "--check", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("node --check failed: %v\n%s", err, output)
	}
}

func TestPage_HasKeysTableLoadingAndDefaultExpandedContracts(t *testing.T) {
	if !strings.Contains(PageHTML, `id="keys-loading"`) {
		t.Fatal("PageHTML is missing #keys-loading element")
	}
	if !strings.Contains(PageHTML, `id="keys-table-wrap"`) {
		t.Fatal("PageHTML is missing #keys-table-wrap element")
	}
	if !strings.Contains(PageHTML, `class="spinner"`) {
		t.Fatal("PageHTML is missing the shared spinner component")
	}
	if !strings.Contains(PageHTML, `class="table-loading"`) {
		t.Fatal("PageHTML is missing the shared table mask component")
	}

	script := extractPageScript(t)
	for _, fn := range []string{"isModelsExpanded", "setKeysLoading"} {
		if !strings.Contains(script, "function "+fn) {
			t.Fatalf("page script missing function %s", fn)
		}
	}
	if !strings.Contains(PageHTML, ".badge-remark") {
		t.Fatal("PageHTML is missing .badge-remark style definition")
	}
	if !strings.Contains(PageHTML, "key-row.is-expanded") {
		t.Fatal("PageHTML is missing key-row.is-expanded style definition")
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping runtime JS evaluation test")
	}
	fnMatch := regexp.MustCompile(`(?s)function isModelsExpanded\(.*?\n\}`).FindString(script)
	if fnMatch == "" {
		t.Fatal("cannot find function isModelsExpanded in script")
	}
	testRunner := `
var state = { expanded: {}, keys: ['k1', 'k2', 'k3'], entries: [
  { usage: { models: [{ model: 'm1' }] } },
  { usage: { models: [{ model: 'm1' }, { model: 'm2' }] } },
  { usage: { models: [] } }
] };
` + fnMatch + `
if (isModelsExpanded('k1', [{ model: 'm1' }]) !== false) {
  console.error('k1 single model should not be expanded by default');
  process.exit(1);
}
if (isModelsExpanded('k2', [{ model: 'm1' }, { model: 'm2' }]) !== true) {
  console.error('k2 multi models should be expanded by default');
  process.exit(1);
}
if (isModelsExpanded('k3', []) !== false) {
  console.error('k3 empty models should not be expanded by default');
  process.exit(1);
}
if (isModelsExpanded('k1') !== false) {
  console.error('k1 fallback lookup should not be expanded');
  process.exit(1);
}
if (isModelsExpanded('k2') !== true) {
  console.error('k2 fallback lookup should be expanded');
  process.exit(1);
}
state.expanded['k1'] = true;
if (isModelsExpanded('k1', [{ model: 'm1' }]) !== true) {
  console.error('k1 should respect state.expanded override to true');
  process.exit(1);
}
state.expanded['k2'] = false;
if (isModelsExpanded('k2', [{ model: 'm1' }, { model: 'm2' }]) !== false) {
  console.error('k2 should respect state.expanded override to false');
  process.exit(1);
}
`
	testScriptPath := filepath.Join(t.TempDir(), "test_expanded.js")
	if err := os.WriteFile(testScriptPath, []byte(testRunner), 0o600); err != nil {
		t.Fatalf("write test runner: %v", err)
	}
	cmd := exec.Command(nodePath, testScriptPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node test failed: %v\n%s", err, string(out))
	}
}

func TestPage_KeyExpiryContract(t *testing.T) {
	if !strings.Contains(PageHTML, `id="key-form-expires"`) {
		t.Fatal("key form is missing the expiry field")
	}
	if strings.Contains(PageHTML, `id="key-form-expires" type="text"`) {
		t.Fatal("the expiry field should be the shared datetime picker, not a raw text input")
	}
	script := extractPageScript(t)
	for _, fn := range []string{"mountDateTimePicker", "buildTimeStepper", "renderCalendar", "sweepExpiredKeys", "buildExpiryBadge"} {
		if !strings.Contains(script, "function "+fn) {
			t.Fatalf("page script missing function %s", fn)
		}
	}
	if !strings.Contains(script, "expiryPicker = mountDateTimePicker(") {
		t.Fatal("the key form should mount the shared datetime picker on #key-form-expires")
	}
	for _, preset := range []string{"datetime.preset_now", "datetime.preset_hour", "datetime.preset_day", "datetime.preset_week", "datetime.preset_month"} {
		if !strings.Contains(script, preset) {
			t.Fatalf("datetime picker missing preset key %s", preset)
		}
	}
	if !strings.Contains(script, "function formatExpiryStamp") {
		t.Fatal("the expiry badge should render the exact local minute, not a coarse countdown")
	}
	if !strings.Contains(script, "padZero(at.getFullYear() % 100)") {
		t.Fatal("the expiry tag should keep a two-digit year so the stamp stays narrow")
	}
	if !strings.Contains(script, "iconMarkup('expiry'") {
		t.Fatal("the expiry tag should be led by the hourglass glyph, not the clock that marks quota resets")
	}
	if !strings.Contains(script, "addEventListener('wheel'") || !strings.Contains(script, "time-unit") {
		t.Fatal("the time steppers should expose hour/minute units and adjust on mouse wheel")
	}
	if !strings.Contains(script, "entry.expired") || !strings.Contains(script, "persistKeys(next)") {
		t.Fatal("page script should sweep server-marked expired keys out of the host list")
	}
	for _, style := range []string{".badge-expiry", ".datetime-popover", ".time-stepper", ".time-value"} {
		if !strings.Contains(PageHTML, style) {
			t.Fatalf("PageHTML is missing the %s style definition", style)
		}
	}
}

func TestPage_KeyMutationsTriggerKeysLoading(t *testing.T) {
	script := extractPageScript(t)
	saveKeyFormMatch := regexp.MustCompile(`(?s)function saveKeyForm\(\)\s*\{.*?\n\}`).FindString(script)
	if saveKeyFormMatch == "" {
		t.Fatal("saveKeyForm function not found")
	}
	if count := strings.Count(saveKeyFormMatch, "setKeysLoading(true)"); count < 2 {
		t.Fatalf("saveKeyForm should call setKeysLoading(true) in both edit and add branches, found %d", count)
	}
	confirmDeleteMatch := regexp.MustCompile(`(?s)function confirmDeleteKey\(.*?\)\s*\{.*?\n\}`).FindString(script)
	if confirmDeleteMatch == "" {
		t.Fatal("confirmDeleteKey function not found")
	}
	if !strings.Contains(confirmDeleteMatch, "setKeysLoading(true)") {
		t.Fatal("confirmDeleteKey should call setKeysLoading(true)")
	}
}

// TestPage_ModernQuotaComponentsContract pins the quota form to the shared
// component layer: a toggle switch, a listbox-backed unit input, preset pills
// and the chip grid all come from ComponentsCSS/ComponentsScript.
func TestPage_ModernQuotaComponentsContract(t *testing.T) {
	if !strings.Contains(PageHTML, `id="key-form-quota-enabled"`) {
		t.Fatal("key-form-quota-enabled should be rendered by the shared toggle switch")
	}

	if !strings.Contains(PageHTML, `class="input-unit-group"`) || !strings.Contains(PageHTML, `id="key-form-quota-limit-unit"`) {
		t.Fatal("quota limit should use .input-unit-group with the shared unit listbox")
	}
	script := extractPageScript(t)
	for _, unit := range []string{"'1000'", "'1000000'", "'1000000000'"} {
		if !strings.Contains(script, "value: "+unit) {
			t.Fatalf("quota unit listbox missing option %s", unit)
		}
	}

	if !strings.Contains(PageHTML, `id="key-form-quota-limits-row"`) {
		t.Fatal("quota token limit and cost limit should sit on the same line")
	}
	// The limit field is manual input: shortcuts and the resolved calculation
	// hint were dropped by design per user preference.
	for _, dropped := range []string{"data-duration=", "quota-duration-calc-hint", "quota-calc-inline", "data-val="} {
		if strings.Contains(PageHTML, dropped) {
			t.Fatalf("quota form should no longer carry %s", dropped)
		}
	}
	if !strings.Contains(PageHTML, `id="key-form-models-container"`) || !strings.Contains(templateScriptComponents, "function mountMultiSelect") {
		t.Fatal("allowed models should be rendered by the shared searchable multi-select component")
	}

	for _, dropped := range []string{"key-form-quota-status", "key-form-chip-field"} {
		if strings.Contains(PageHTML, dropped) {
			t.Fatalf("key form should no longer carry %s", dropped)
		}
	}

	if !strings.Contains(script, "function validateQuotaForm") {
		t.Fatal("key form should carry validateQuotaForm to reject zero/empty limits")
	}
	if !strings.Contains(script, "'error.quota_limit_required'") || !strings.Contains(script, "'error.quota_cost_required'") {
		t.Fatal("key form should reference quota limit and cost required validation messages")
	}
	if !strings.Contains(script, "'error.quota_rule_required'") || !strings.Contains(script, "'error.quota_cost_models_required'") {
		t.Fatal("key form should reference quota rule and cost models required validation messages")
	}
	if !strings.Contains(PageHTML, `id="key-form-quota-window-row"`) {
		t.Fatal("key-form should have key-form-quota-window-row for model-only mode toggling")
	}
	style := extractPageStyle(t)
	if !strings.Contains(style, ".chip-check") || !strings.Contains(style, "max-width: 0") || !strings.Contains(style, ".chip.is-selected .chip-check") {
		t.Fatal("the chip check icon should collapse to zero width when unselected to keep text centered")
	}

	if !strings.Contains(PageHTML, `id="key-form-quota-duration-unit"`) || !strings.Contains(PageHTML, `id="key-form-quota-duration-sec"`) {
		t.Fatal("window duration should use the shared listbox with a resolved-seconds field")
	}
	for _, unit := range []string{"'60'", "'3600'", "'86400'"} {
		if !strings.Contains(script, "value: "+unit) {
			t.Fatalf("duration unit listbox missing option %s", unit)
		}
	}

	if !strings.Contains(templateStyleBase, `-webkit-outer-spin-button`) {
		t.Fatal("the base layer should hide the native number spin arrows")
	}
}

// TestPage_RefreshShowsLoadingState pins the refresh feedback: the shell button
// carries the shared spinner, the runtime toggles .is-loading on it, and the
// table mask covers the first paint and every explicit refresh.
func TestPage_RefreshShowsLoadingState(t *testing.T) {
	if !refreshSpinnerPattern.MatchString(PageHTML) {
		t.Fatal("the refresh button should carry the shared spinner")
	}
	if !strings.Contains(extractPageStyle(t), ".btn.is-loading .spinner") {
		t.Fatal("the component layer should reveal the button spinner while loading")
	}

	script := extractPageScript(t)
	if !strings.Contains(script, "function setRefreshLoading") {
		t.Fatal("page script is missing setRefreshLoading")
	}
	refreshAll := regexp.MustCompile(`(?s)function refreshAll\(options\)\s*\{.*?\n\}`).FindString(script)
	if refreshAll == "" {
		t.Fatal("refreshAll function not found")
	}
	for _, call := range []string{"setRefreshLoading(true)", "setRefreshLoading(false)", "setKeysLoading(true)"} {
		if !strings.Contains(refreshAll, call) {
			t.Fatalf("refreshAll should call %s so a refresh is always visible", call)
		}
	}
}

// TestPage_EventDrivenAndUsageIntervalContract ensures that silent auto-refresh
// only polls resolve (refreshUsage), while key mutations use event-driven refreshKeys
// and do not poll settings.
func TestPage_EventDrivenAndUsageIntervalContract(t *testing.T) {
	script := extractPageScript(t)

	autoRefresh := regexp.MustCompile(`(?s)function startAutoRefresh\(\)\s*\{.*?\n\}`).FindString(script)
	if autoRefresh == "" {
		t.Fatal("startAutoRefresh function not found")
	}
	if !strings.Contains(autoRefresh, "refreshUsage({ silent: true })") {
		t.Fatalf("startAutoRefresh should only invoke refreshUsage, got:\n%s", autoRefresh)
	}
	if strings.Contains(autoRefresh, "refreshAll") {
		t.Fatalf("startAutoRefresh should not invoke refreshAll directly:\n%s", autoRefresh)
	}

	refreshUsage := regexp.MustCompile(`(?s)function refreshUsage\(options\)\s*\{.*?\n\}`).FindString(script)
	if refreshUsage == "" {
		t.Fatal("refreshUsage function not found")
	}
	if !strings.Contains(refreshUsage, "loadEntries(false)") {
		t.Fatal("refreshUsage must query loadEntries to resolve usage metrics")
	}
	if strings.Contains(refreshUsage, "loadSettings") || strings.Contains(refreshUsage, "loadKeys") {
		t.Fatal("refreshUsage must never poll settings or host keys")
	}

	refreshKeys := regexp.MustCompile(`(?s)function refreshKeys\(options\)\s*\{.*?\n\}`).FindString(script)
	if refreshKeys == "" {
		t.Fatal("refreshKeys function not found")
	}
	if !strings.Contains(refreshKeys, "loadKeys()") {
		t.Fatal("refreshKeys must call loadKeys to update keys list and usage")
	}
	if strings.Contains(refreshKeys, "loadSettings") {
		t.Fatal("refreshKeys must not poll settings")
	}
}

// TestPage_RetentionSaveFollowsTheField pins the retention action contract: it
// starts disabled, enables only when the field diverges from the persisted
// value, and owns the shared spinner while the PUT is in flight.
func TestPage_RetentionSaveFollowsTheField(t *testing.T) {
	if !retentionSavePattern.MatchString(PageHTML) {
		t.Fatal("the retention save button should start disabled and carry the shared spinner")
	}

	script := extractPageScript(t)
	for _, fragment := range []string{
		"function syncRetentionSaveState",
		"function setRetentionSaving",
		"button.disabled = entered === null || saved === null || entered === saved;",
		"button.classList.toggle('is-loading', saving);",
		"retInput.addEventListener('input', syncRetentionSaveState);",
	} {
		if !strings.Contains(script, fragment) {
			t.Fatalf("retention save wiring is missing %q", fragment)
		}
	}

	saveFn := regexp.MustCompile(`(?s)function saveRetentionDays\(\)\s*\{.*?\n\}`).FindString(script)
	if saveFn == "" {
		t.Fatal("saveRetentionDays function not found")
	}
	for _, call := range []string{"setRetentionSaving(true)", "setRetentionSaving(false)"} {
		if !strings.Contains(saveFn, call) {
			t.Fatalf("saveRetentionDays should call %s", call)
		}
	}
}

// TestPage_SearchClearCentresItsGlyph guards the reported regression: the
// leading glyph rule was a descendant selector, so it also absolutely
// positioned the clear button's cross and pushed it out of the button.
func TestPage_SearchClearCentresItsGlyph(t *testing.T) {
	style := extractPageStyle(t)
	if !strings.Contains(style, ".search > .icon {") {
		t.Fatal("only the leading search glyph should be absolutely positioned")
	}
	if strings.Contains(style, ".search .icon {") {
		t.Fatal("the descendant selector would reposition the clear button glyph")
	}
	if !strings.Contains(style, ".search-clear .icon {") || !regexp.MustCompile(`(?s)\.search-clear \.icon \{.*?position: static;`).MatchString(style) {
		t.Fatal("the clear button glyph should stay in its flex box")
	}
}

// TestPage_ResistsPasswordManagerAutofill pins the reported fix: the key
// dialog is not advertised as a savable credential, and the filter starts
// read-only so the password manager has nothing to populate on load. The guard
// is released on first interaction instead of clearing the field on a timer.
func TestPage_ResistsPasswordManagerAutofill(t *testing.T) {
	filterTag := regexp.MustCompile(`<input id="keys-filter"[^>]*>`).FindString(PageHTML)
	if filterTag == "" {
		t.Fatal("keys filter input not found")
	}
	for _, attr := range []string{`name="keys-filter-query"`, `autocomplete="off"`, `readonly`, `data-lpignore="true"`, `data-1p-ignore`, `data-bwignore`, `spellcheck="false"`} {
		if !strings.Contains(filterTag, attr) {
			t.Fatalf("keys filter should carry %s to resist autofill", attr)
		}
	}

	keyTag := regexp.MustCompile(`<input id="key-modal-input"[^>]*>`).FindString(PageHTML)
	if keyTag == "" {
		t.Fatal("management key input not found")
	}
	for _, attr := range []string{`type="password"`, `placeholder="Management Key"`, `autocomplete="off"`} {
		if !strings.Contains(keyTag, attr) {
			t.Fatalf("management key input should carry %s for password manager identification", attr)
		}
	}
	for _, forbidden := range []string{`autocomplete="new-password"`, `data-bwignore`} {
		if strings.Contains(keyTag, forbidden) {
			t.Fatalf("management key input must not carry %s which causes Bitwarden to trigger password generator or ignore credentials", forbidden)
		}
	}

	formTag := regexp.MustCompile(`<form id="key-form"[^>]*>`).FindString(PageHTML)
	for _, attr := range []string{`autocomplete="off"`, `data-bwignore="true"`, `data-lpignore="true"`, `data-1p-ignore`} {
		if !strings.Contains(formTag, attr) {
			t.Fatalf("key-form should carry %s to prevent password managers from latching on", attr)
		}
	}

	remarkTag := regexp.MustCompile(`<textarea id="key-form-remark"[^>]*>`).FindString(PageHTML)
	for _, attr := range []string{`data-bwignore="true"`, `data-lpignore="true"`, `data-1p-ignore`} {
		if !strings.Contains(remarkTag, attr) {
			t.Fatalf("key-form remark textarea should carry %s to prevent password managers from latching on", attr)
		}
	}

	script := extractPageScript(t)
	for _, fragment := range []string{"var unlockFilter = function", "filter.addEventListener('focus', unlockFilter)", "filter.addEventListener('pointerdown', unlockFilter)"} {
		if !strings.Contains(script, fragment) {
			t.Fatalf("filter unlock wiring is missing %q", fragment)
		}
	}
	if strings.Contains(script, "clearAutofilledFilter") {
		t.Fatal("the filter must not be cleared on a timer after load")
	}

	style := extractPageStyle(t)
	if !regexp.MustCompile(`(?s)\.search input\[readonly\] \{.*?background: var\(--bg-card\)`).MatchString(style) {
		t.Fatal("the read-only filter must keep its normal background")
	}
}

// TestPage_SwitchTokensAreDeclaredEverywhere guards the reported regression: the
// off-state track was --bg-subtle, which vanished on the --bg-subtle quota
// header, leaving only the knob visible.
func TestPage_SwitchTokensAreDeclaredEverywhere(t *testing.T) {
	style := extractPageStyle(t)
	for _, token := range []string{"--switch-knob:", "--switch-track:", "--switch-track-border:"} {
		if count := strings.Count(style, token); count != 4 {
			t.Fatalf("token %s is declared %d times; every theme block needs it", token, count)
		}
	}

	track := regexp.MustCompile(`(?s)\.toggle-slider \{(.*?)\}`).FindStringSubmatch(style)
	if track == nil {
		t.Fatal("the component layer declares no .toggle-slider rule")
	}
	if !strings.Contains(track[1], "var(--switch-track)") {
		t.Fatal(".toggle-slider must paint the dedicated switch track, not a page surface")
	}
}

// TestPage_UsesNoNativeFormControls enforces the design rule behind the
// component layer: the page never paints a browser widget. Selects, option
// lists, radios, date pickers and file inputs are replaced by components; the
// only native element left is the checkbox inside a toggle switch, which keeps
// the switch keyboard- and screen-reader-accessible while .toggle-slider paints
// it.
func TestPage_UsesNoNativeFormControls(t *testing.T) {
	markup := extractBodyMarkup(t)
	for _, control := range []string{"<select", "<option", "<datalist", "<progress", "<meter", "<details", "<summary", "<output", "<fieldset", "<legend"} {
		if strings.Contains(markup, control) {
			t.Fatalf("page renders the native control %s; use the component layer instead", control)
		}
	}
	for _, inputType := range []string{"date", "datetime-local", "time", "month", "week", "range", "color", "file", "radio"} {
		if strings.Contains(markup, `type="`+inputType+`"`) {
			t.Fatalf("page renders a native input[type=%s]; use the component layer instead", inputType)
		}
	}

	checkboxCount := strings.Count(markup, `type="checkbox"`)
	switchCount := strings.Count(markup, `class="toggle-switch"`)
	if checkboxCount == 0 || checkboxCount != switchCount {
		t.Fatalf("found %d checkboxes but %d toggle switches; every checkbox must be painted by the shared switch", checkboxCount, switchCount)
	}

	numberCount := strings.Count(markup, `type="number"`)
	unitCount := strings.Count(markup, `class="input-unit-group"`)
	if numberCount == 0 || numberCount != unitCount {
		t.Fatalf("found %d number inputs but %d unit groups; every numeric field needs the shared number+unit input", numberCount, unitCount)
	}
}

// TestPage_HasNoInlineStyles keeps every declaration in the stylesheet: an
// inline style is how a component silently forks from the design system.
func TestPage_HasNoInlineStyles(t *testing.T) {
	markup := extractBodyMarkup(t)
	for _, pattern := range []string{` style="`, ` style='`} {
		if strings.Contains(markup, pattern) {
			t.Fatalf("markup carries the inline style %q; move the rule into the component layer", pattern)
		}
	}
	if matches := inlineStyleAssign.FindAllString(extractPageScript(t), -1); len(matches) > 0 {
		t.Fatalf("script assigns inline styles %v; use a component class instead", matches)
	}
}

// TestPage_SharesOneGlyphTable keeps every inline SVG resolved from pageIcons,
// so markup and runtime icons cannot drift apart.
func TestPage_SharesOneGlyphTable(t *testing.T) {
	for _, glyph := range []string{"refresh", "search", "calendar", "unit", "plus", "close", "copy", "check", "edit", "trash", "chevron", "prev", "next", "quota", "clock", "expiry", "warning", "github", "key", "sliders", "help"} {
		if _, ok := pageIcons[glyph]; !ok {
			t.Fatalf("glyph %s is missing from the shared icon table", glyph)
		}
	}
	if !strings.Contains(PageHTML, "var PAGE_ICONS = {") {
		t.Fatal("the page runtime does not receive the shared glyph table")
	}
	if matches := iconPlaceholder.FindAllString(PageHTML, -1); len(matches) > 0 {
		t.Fatalf("page still contains unresolved icon placeholders: %v", matches)
	}
}

// TestPage_LastSeenColumnUsesLifetimeEntry pins the column contract: the header
// exists, the cell reads the entry-level lifetime value instead of the
// window-scoped usage block, and the shared timestamp formatter is reused.
func TestPage_LastSeenColumnUsesLifetimeEntry(t *testing.T) {
	if !strings.Contains(PageHTML, `data-i18n="keys.column.last_seen"`) {
		t.Fatal("the keys table should declare a last seen column")
	}
	script := extractPageScript(t)
	for _, fragment := range []string{
		"item.last_seen ? formatTimestamp(item.last_seen) : '—'",
		"keys.column.last_seen",
	} {
		if !strings.Contains(script, fragment) {
			t.Fatalf("last seen column wiring is missing %q", fragment)
		}
	}
	if strings.Contains(script, "function formatLastSeen") {
		t.Fatal("last seen should reuse formatTimestamp instead of a second formatter")
	}
	if !strings.Contains(script, "table.tHead.rows[0].cells.length") {
		t.Fatal("column count must read the direct header; nested model tables would inflate it")
	}
	if strings.Contains(script, "colSpan = 9") {
		t.Fatal("full-width rows must derive their span from the header, not a fixed column count")
	}
	if !strings.Contains(script, "function keyTableColumnCount") || !strings.Contains(script, "cell.colSpan = keyTableColumnCount();") {
		t.Fatal("detail and empty rows should span every table column")
	}
}

// TestPage_DetailRowIsRecessed pins the hierarchy fix: the expanded detail area
// uses the page-owned inset surface instead of the same token as the table
// header, and hover never repaints it.
func TestPage_DetailRowIsRecessed(t *testing.T) {
	style := extractPageStyle(t)
	detail := regexp.MustCompile(`(?s)\.detail-row > td \{.*?\}`).FindString(style)
	if detail == "" || !strings.Contains(detail, "background: var(--bg-inset);") {
		t.Fatal("the detail row should sit on the inset surface")
	}
	if strings.Contains(style, ".detail-row:hover") {
		t.Fatal("hover must not repaint the detail well")
	}
	if !strings.Contains(style, ".data-table tbody tr:not(.detail-row):hover td") {
		t.Fatal("the generic row hover should exclude the detail row")
	}
	if count := strings.Count(style, "--bg-inset:"); count != 4 {
		t.Fatalf("--bg-inset declared %d times, want once per theme block", count)
	}
	if !strings.Contains(style, ".data-table > thead > tr > th") {
		t.Fatal("the main table thead should be specifically selected to avoid sticky collision with nested tables")
	}
	if !strings.Contains(style, ".detail-table thead th {\n  position: static;") {
		t.Fatal("nested detail table thead must stay static so it never obscures the sticky main table header")
	}
}

// TestPage_QuotaBadgeExplainsItself pins the remark-column quota tags: both tags
// are icon led (gauge for usage/limit, clock for the reset), the visible quota
// tag carries no label word, and the reset tag counts down while its tooltip
// keeps the exact local instant.
func TestPage_QuotaBadgeExplainsItself(t *testing.T) {
	script := extractPageScript(t)
	for _, fragment := range []string{
		"function buildQuotaBadge",
		"iconMarkup('quota'",
		"formatTokenValue(quota.used_value) + ' / '",
		"function buildQuotaResetBadge",
		"iconMarkup('clock'",
		"'keys.quota_reset_title'",
		"formatTimestamp(quota.reset_at)",
	} {
		if !strings.Contains(script, fragment) {
			t.Fatalf("page script is missing %s", fragment)
		}
	}
	if strings.Contains(script, "'keys.quota_badge'") || strings.Contains(script, "'限额:") {
		t.Fatal("the quota tag should be icon led, without a label word")
	}
	if strings.Contains(script, "reset_at.substring") {
		t.Fatal("the reset time must be parsed as an instant, not truncated out of the UTC string")
	}

	if !strings.Contains(PageHTML, `class="col-remark"`) {
		t.Fatal("the remark column should be marked as the flexible column")
	}
	if !strings.Contains(extractPageStyle(t), ".data-table th.col-remark { width: 100%; }") {
		t.Fatal("the remark column should absorb the table's leftover width")
	}
}

// TestPage_RemarkTagsShareOneShape pins the reported misalignment: the remark
// column renders one tag row, and every tag in it shares a single metric block,
// so a row reads as one set instead of four drifting look-alikes.
func TestPage_RemarkTagsShareOneShape(t *testing.T) {
	script := extractPageScript(t)
	if !strings.Contains(script, "className = 'tag-row'") {
		t.Fatal("the remark column must render its tags inside one .tag-row")
	}

	style := extractPageStyle(t)
	metrics := sharedTagMetricsPattern.FindStringSubmatch(style)
	if metrics == nil {
		t.Fatal("the remark tags should share one metric block")
	}
	for _, declaration := range []string{
		"display: inline-flex",
		"min-height: 18px",
		"padding: 0 6px",
		"border-radius: var(--radius-pill)",
		"font-size: 11.5px",
		"font-weight: 600",
	} {
		if !strings.Contains(metrics[1], declaration) {
			t.Fatalf("shared tag metrics are missing %q", declaration)
		}
	}
	if !strings.Contains(style, ".tag-row {") {
		t.Fatal("the component layer should declare the .tag-row container")
	}

	// UI fonts leave descent space below the baseline, so the glyphs need a small
	// upward nudge to look centred in the pill.
	optical := regexp.MustCompile(`(?s)\.badge-remark > span,\s*\.badge-quota > span,\s*\.badge-reset > span,\s*\.badge-models > span \{(.*?)\}`).FindStringSubmatch(style)
	if optical == nil || !strings.Contains(optical[1], "translateY(") {
		t.Fatal("the tag text should be optically centred inside its pill")
	}
	if !strings.Contains(script, "remarkText.textContent") {
		t.Fatal("the remark text should live in its own span so the nudge applies")
	}
	if !strings.Contains(style, ".data-table td.remark {\n  padding-top: 0;\n  padding-bottom: 0;\n}") {
		t.Fatal("the remark table cell should strip vertical padding to fit multiline tags without inflating row height")
	}
}

// TestPage_ResetCountdown covers the compact countdown of the reset tag.
func TestPage_ResetCountdown(t *testing.T) {
	script := extractPageScript(t)
	countdownFn := regexp.MustCompile(`(?s)function formatRemaining\(.*?\n\}`).FindString(script)
	if countdownFn == "" {
		t.Fatal("cannot extract formatRemaining from the page script")
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping the countdown check")
	}

	runner := countdownFn + `
function at(offsetSeconds) {
  return new Date(Date.now() + offsetSeconds * 1000).toISOString();
}
// Offsets carry a half-second of slack: the implementation floors against the
// real clock, so an exact boundary would flake by one second.
function check(offset, want) {
  var got = formatRemaining(at(offset));
  if (got !== want) {
    console.error('formatRemaining(+' + offset + 's) = ' + got + ', want ' + want);
    process.exit(1);
  }
}
check(30.5, '30s');
check(59.5, '59s');
check(0, '0s');
check(-60, '0s');
check(65.5, '1m');
check(3599.5, '59m');
check(3601.5, '1h');
check(86399.5, '23h');
check(90061.5, '1d');
check(200000.5, '2d');
if (formatRemaining('') !== '—' || formatRemaining('nonsense') !== '—') {
  console.error('an empty or unparsable instant must render as a dash');
  process.exit(1);
}
`
	testScriptPath := filepath.Join(t.TempDir(), "test_countdown.js")
	if err := os.WriteFile(testScriptPath, []byte(runner), 0o600); err != nil {
		t.Fatalf("write test runner: %v", err)
	}
	if out, err := exec.Command(nodePath, testScriptPath).CombinedOutput(); err != nil {
		t.Fatalf("node test failed: %v\n%s", err, string(out))
	}
}

// TestPage_TokenUnitsFollowTheValue pins the unit rule behind the badge: a value
// below the selected unit keeps the next smaller unit, so 1K against a 1M limit
// reads "1K" and never "0M"/"0B".
func TestPage_TokenUnitsFollowTheValue(t *testing.T) {
	script := extractPageScript(t)
	numberFn := regexp.MustCompile(`(?s)function formatNumber\(.*?\n\}`).FindString(script)
	unitFn := regexp.MustCompile(`(?s)function formatTokenValue\(.*?\n\}`).FindString(script)
	if numberFn == "" || unitFn == "" {
		t.Fatal("cannot extract formatNumber/formatTokenValue from the page script")
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping the token unit check")
	}

	runner := `
var state = { tokenUnit: 2 };
var TOKEN_UNITS = ['', 'K', 'M', 'B'];
` + numberFn + "\n" + unitFn + `
function check(value, want) {
  var got = formatTokenValue(value);
  if (got !== want) {
    console.error('formatTokenValue(' + value + ') = ' + got + ', want ' + want);
    process.exit(1);
  }
}
check(1000, '1K');
check(1000000, '1M');
check(1500, '1.5K');
check(999, '999');
check(0, '0');
check(1500000000, '1500M');
state.tokenUnit = 3;
check(1000, '1K');
check(0, '0');
`
	testScriptPath := filepath.Join(t.TempDir(), "test_token_units.js")
	if err := os.WriteFile(testScriptPath, []byte(runner), 0o600); err != nil {
		t.Fatalf("write test runner: %v", err)
	}
	if out, err := exec.Command(nodePath, testScriptPath).CombinedOutput(); err != nil {
		t.Fatalf("node test failed: %v\n%s", err, string(out))
	}
}

func extractDictionaries(t *testing.T, script string) map[string]map[string]bool {
	t.Helper()
	match := regexp.MustCompile(`(?s)var I18N = \{(.*?)\n\};`).FindStringSubmatch(script)
	if match == nil {
		t.Fatal("page script does not declare the I18N dictionary")
	}

	out := map[string]map[string]bool{}
	for _, language := range []string{"zh-CN", "en-US"} {
		start := strings.Index(match[1], "'"+language+"'")
		if start < 0 {
			t.Fatalf("dictionary %s is missing", language)
		}
		body := match[1][start:]
		if next := strings.Index(body[1:], "'en-US'"); language == "zh-CN" && next >= 0 {
			body = body[:next+1]
		}
		keys := map[string]bool{}
		for _, key := range regexp.MustCompile(`'([a-zA-Z0-9_.]+)'\s*:`).FindAllStringSubmatch(body, -1) {
			keys[key[1]] = true
		}
		delete(keys, language)
		out[language] = keys
	}
	return out
}

func TestPage_RenderKeysCleansBodyBeforeAppend(t *testing.T) {
	script := extractPageScript(t)
	if !strings.Contains(script, "body.textContent = '';") {
		t.Fatal("renderKeys must clear body.textContent before appending rows to prevent duplicate items on refresh")
	}
}

func TestPage_HostModelsDiscoveryContract(t *testing.T) {
	script := extractPageScript(t)
	for _, token := range []string{
		"var V1_MODELS_PATH = '/v1/models';",
		"function extractModelIds",
		"function fetchHostModels",
		"function loadAvailableModels",
	} {
		if !strings.Contains(script, token) {
			t.Fatalf("page script missing %s", token)
		}
	}
	fetchHostModelsFn := regexp.MustCompile(`(?s)function fetchHostModels\(.*?\n\}`).FindString(script)
	if fetchHostModelsFn == "" {
		t.Fatal("cannot find function fetchHostModels in script")
	}
	if strings.Contains(fetchHostModelsFn, "managementKey") || strings.Contains(fetchHostModelsFn, "X-Management-Key") {
		t.Fatalf("fetchHostModels must NEVER send managementKey or X-Management-Key to /v1/models:\n%s", fetchHostModelsFn)
	}
	if strings.Contains(script, "var MODELS_PATH") || strings.Contains(script, "PLUGIN_BASE + '/models'") {
		t.Fatal("MODELS_PATH should be removed because plugin does not serve a /models endpoint")
	}
	loadAvailableModelsFn := regexp.MustCompile(`(?s)function loadAvailableModels\(.*?\n\}`).FindString(script)
	if strings.Contains(loadAvailableModelsFn, "apiFetch") {
		t.Fatalf("loadAvailableModels fallback must not call apiFetch:\n%s", loadAvailableModelsFn)
	}
	refreshAllFn := regexp.MustCompile(`(?s)function refreshAll\(options\)\s*\{.*?\n\}`).FindString(script)
	keysIndex := strings.Index(refreshAllFn, "loadKeys()")
	settingsIndex := strings.Index(refreshAllFn, "loadSettings()")
	if keysIndex < 0 || settingsIndex < 0 || keysIndex > settingsIndex {
		t.Fatalf("refreshAll must loadKeys() before loadSettings() so state.keys is available:\n%s", refreshAllFn)
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping runtime JS evaluation test")
	}

	extractFn := regexp.MustCompile(`(?s)function extractModelIds\(.*?\n\}`).FindString(script)
	if extractFn == "" {
		t.Fatal("cannot find function extractModelIds in script")
	}

	testRunner := extractFn + `
var test1 = extractModelIds({ object: 'list', data: [{ id: 'gpt-5.6' }, { id: 'claude-sonnet-4-6' }] });
if (test1.length !== 2 || test1[0] !== 'gpt-5.6' || test1[1] !== 'claude-sonnet-4-6') {
  console.error('failed test1:', test1);
  process.exit(1);
}

var test2 = extractModelIds({ models: ['gemini-2.5-pro', 'gemini-4-argon'] });
if (test2.length !== 2 || test2[0] !== 'gemini-2.5-pro' || test2[1] !== 'gemini-4-argon') {
  console.error('failed test2:', test2);
  process.exit(1);
}

var test3 = extractModelIds([{ name: 'named-model' }, 'raw-model', '', null, { id: 'id-model' }]);
if (test3.length !== 3 || test3[0] !== 'named-model' || test3[1] !== 'raw-model' || test3[2] !== 'id-model') {
  console.error('failed test3:', test3);
  process.exit(1);
}

var testEmpty = extractModelIds(null);
if (!Array.isArray(testEmpty) || testEmpty.length !== 0) {
  console.error('failed testEmpty:', testEmpty);
  process.exit(1);
}
`
	cmd := exec.Command(nodePath, "-e", testRunner)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node test runner failed: %v, output: %s", err, string(output))
	}
}

func TestPage_DefaultsAndMaskedKeyContract(t *testing.T) {
	if !strings.Contains(PageHTML, `id="key-form-raw-value" type="hidden"`) {
		t.Fatal("key-form should have hidden input key-form-raw-value for raw key storage")
	}

	if strings.Contains(PageHTML, `class="switch-row quota-switch-header"`) {
		t.Fatal("quota card header should not carry switch-row to avoid unwanted margins/borders")
	}

	script := extractPageScript(t)
	for _, fragment := range []string{
		"tokenUnit: 3",
		"rawInput.value = value",
		"input.value = maskKey(value)",
		"var bounds = dateRangeBounds()",
	} {
		if !strings.Contains(script, fragment) {
			t.Fatalf("script is missing expected contract fragment %q", fragment)
		}
	}
}

// TestPage_DateRangePresetsFollowTheirMeaning guards the reported drift: a preset
// used to be persisted as the concrete instants of the day it was picked, so a
// stored "last 7 days" kept replaying an old window and stopped reaching the
// newest retained data.
func TestPage_DateRangePresetsFollowTheirMeaning(t *testing.T) {
	script := extractPageScript(t)
	extract := func(name string) string {
		fn := regexp.MustCompile(`(?s)function ` + name + `\(.*?\n\}`).FindString(script)
		if fn == "" {
			t.Fatalf("cannot extract %s from the page script", name)
		}
		return fn
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping the date range check")
	}

	runner := `
var window = {};
var mockStorage = {};
function readStorage(win, type, key) { return mockStorage[key] || ''; }
function writeStorage(win, type, key, value) { mockStorage[key] = String(value); }
var RANGE_STORAGE_KEY = 'range';
var state = { settings: { retention_days: 30 } };
` + extract("padZero") + "\n" + extract("formatDateStr") + "\n" + extract("formatRangeLabel") + "\n" +
		extract("retentionDays") + "\n" + extract("dateRangeBounds") + "\n" + extract("clampDateRange") + "\n" +
		extract("presetWindow") + "\n" + extract("resolveDateRange") + "\n" + extract("restoreDateRange") + "\n" +
		extract("saveDateRange") + `
var DATE_RANGE_MILESTONE_DAYS = [7, 30, 60, 90, 180, 365];
function t(key) { return key; }
function tf(key, values) { return key + ':' + values.days; }
` + extract("formatLastDaysLabel") + "\n" + extract("dateRangePresetDefs") + `
function resolveStored() {
  var saved = restoreDateRange();
  return resolveDateRange(saved.mode, saved.start, saved.end);
}
function near(actual, expected, slackMs, label) {
  if (Math.abs(actual.getTime() - expected.getTime()) > slackMs) {
    console.error(label + ': ' + actual.toISOString() + ' is not within ' + slackMs + 'ms of ' + expected.toISOString());
    process.exit(1);
  }
}

var now = new Date();
var stale = new Date(now.getTime() - 40 * 86400 * 1000);

// A "last 7 days" selection stored 40 days ago must slide back to the present.
mockStorage[RANGE_STORAGE_KEY] = JSON.stringify({
  mode: 'last_7_days',
  start: stale.toISOString(),
  end: new Date(stale.getTime() + 86400 * 1000).toISOString()
});
var week = resolveStored();
near(week.end, now, 5000, 'last_7_days end');
near(week.start, new Date(now.getTime() - 7 * 86400 * 1000), 5000, 'last_7_days start');
if (week.mode !== 'last_7_days') {
  console.error('last_7_days should keep its meaning, got ' + week.mode);
  process.exit(1);
}

// "Last 30 days" against 30-day retention clips to the retained window instead
// of being demoted to a frozen custom selection.
mockStorage[RANGE_STORAGE_KEY] = JSON.stringify({
  mode: 'last_30_days',
  start: stale.toISOString(),
  end: new Date(stale.getTime() + 86400 * 1000).toISOString()
});
var month = resolveStored();
near(month.end, now, 5000, 'last_30_days end');
near(month.start, dateRangeBounds().min, 1000, 'last_30_days start');
if (month.mode !== 'last_30_days') {
  console.error('last_30_days should keep its meaning, got ' + month.mode);
  process.exit(1);
}

// A relative mode stores no instants at all: nothing stale can be replayed.
state.dateRange = { mode: 'last_7_days', start: now, end: now };
saveDateRange();
var presetRecord = JSON.parse(mockStorage[RANGE_STORAGE_KEY]);
if (presetRecord.mode !== 'last_7_days' || 'start' in presetRecord || 'end' in presetRecord) {
  console.error('a relative selection must persist only its meaning', presetRecord);
  process.exit(1);
}

// A custom window keeps the instants the user picked.
var customStart = new Date(now.getTime() - 3 * 86400 * 1000);
var customEnd = new Date(now.getTime() - 2 * 86400 * 1000);
state.dateRange = { mode: 'custom', start: customStart, end: customEnd };
saveDateRange();
var customRecord = JSON.parse(mockStorage[RANGE_STORAGE_KEY]);
if (customRecord.start !== customStart.toISOString() || customRecord.end !== customEnd.toISOString()) {
  console.error('a custom selection must persist its instants', customRecord);
  process.exit(1);
}
mockStorage[RANGE_STORAGE_KEY] = JSON.stringify(customRecord);
var custom = resolveStored();
if (custom.mode !== 'custom' || custom.start.getTime() !== customStart.getTime() || custom.end.getTime() !== customEnd.getTime()) {
  console.error('custom window must survive untouched', custom);
  process.exit(1);
}

function assertModes(retention, expected) {
  state.settings.retention_days = retention;
  var actual = dateRangePresetDefs().map(function (item) { return item.mode; });
  if (JSON.stringify(actual) !== JSON.stringify(expected)) {
    console.error('retention ' + retention + ': expected ' + JSON.stringify(expected) + ', got ' + JSON.stringify(actual));
    process.exit(1);
  }
}

assertModes(30, ['last_5_hours', 'last_7_days', 'last_30_days', 'this_month']);
assertModes(60, ['last_5_hours', 'last_7_days', 'last_30_days', 'last_60_days', 'this_month']);
assertModes(90, ['last_5_hours', 'last_7_days', 'last_30_days', 'last_60_days', 'last_90_days', 'this_month']);
assertModes(45, ['last_5_hours', 'last_7_days', 'last_30_days', 'last_45_days', 'this_month']);
assertModes(14, ['last_5_hours', 'last_7_days', 'last_14_days', 'this_month']);

state.settings.retention_days = 90;
var default90 = resolveDateRange('', null, null);
if (default90.mode !== 'last_90_days') {
  console.error('default mode for retention 90 should be last_90_days, got ' + default90.mode);
  process.exit(1);
}
near(default90.start, dateRangeBounds().min, 1000, 'default90 start');

var p90 = presetWindow('last_90_days');
near(p90.start, new Date(now.getTime() - 90 * 86400 * 1000), 5000, 'last_90_days start');
`
	testScriptPath := filepath.Join(t.TempDir(), "test_date_range.js")
	if err := os.WriteFile(testScriptPath, []byte(runner), 0o600); err != nil {
		t.Fatalf("write test runner: %v", err)
	}
	if out, err := exec.Command(nodePath, testScriptPath).CombinedOutput(); err != nil {
		t.Fatalf("node test failed: %v\n%s", err, string(out))
	}
}

func TestPage_SettingsCacheFilesAndUsageHintContract(t *testing.T) {
	if strings.Contains(PageHTML, `data-i18n="settings.usage_hint"`) {
		t.Fatal("settings.usage_hint should be removed from page markup")
	}
	if !strings.Contains(PageHTML, `id="settings-cache-files"`) {
		t.Fatal("settings page markup should include settings-cache-files container")
	}
	if !strings.Contains(PageHTML, `data-i18n="settings.cache_files_title"`) {
		t.Fatal("settings page markup should include cache files title")
	}

	script := extractPageScript(t)
	for _, fragment := range []string{
		"renderCacheFiles()",
		"function formatBytes(bytes)",
		"loadSettings().catch",
	} {
		if !strings.Contains(script, fragment) {
			t.Fatalf("script is missing expected cache files contract fragment %q", fragment)
		}
	}
}

func TestPage_KeySortingAndModelFailuresContract(t *testing.T) {
	// 1. Verify markup contract for sortable columns
	for _, col := range []string{`data-sort="last_seen"`, `data-sort="requests"`, `data-sort="failed"`, `data-sort="total"`} {
		if !strings.Contains(PageHTML, col) {
			t.Fatalf("PageHTML is missing sortable column marker %s", col)
		}
	}
	if !strings.Contains(PageHTML, "th-sortable") {
		t.Fatal("PageHTML is missing th-sortable CSS class")
	}

	// 2. Verify script fragments
	script := extractPageScript(t)
	for _, fragment := range []string{
		"KEYS_SORT_STORAGE_KEY",
		"function readStoredSort()",
		"function writeStoredSort(sort)",
		"function toggleKeySort(field)",
		"function updateSortHeaders()",
		"openFailuresModal(keyIndex, mName)",
		"function openFailuresModal(index, initialModel)",
		"function maskCredential(value)",
		"failures.filter_code",
		"failures.filter_auth",
		"failures.all_codes",
		"failures.all_credentials",
		"triggerLabel: maskCredential",
		"clearable: true",
		"placeholderKey: 'failures.all_keys'",
		"clearTitleKey: 'failures.clear_filter'",
		"emptyKey: 'failures.no_options'",
		"inlineSearch: true",
		"select-clear-action",
		"failure-filter-code",
		"failure-filter-model",
		"failure-credential-badge",
	} {
		if !strings.Contains(script, fragment) {
			t.Fatalf("script is missing expected contract fragment %q", fragment)
		}
	}

	// 3. Run node eval for sort logic and storage
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping runtime JS evaluation test")
	}

	testRunner := `
var mockStorage = {};
function readStorage(win, type, key) {
  return mockStorage[key] || '';
}
function writeStorage(win, type, key, val) {
  mockStorage[key] = String(val);
  return true;
}
var KEYS_SORT_STORAGE_KEY = 'cpa-secret-manager-keys-sort';

var DEFAULT_KEYS_SORT = { field: 'last_seen', order: 'desc' };

function readStoredSort() {
  var stored = readStorage(null, 'localStorage', KEYS_SORT_STORAGE_KEY);
  if (!stored) {
    return DEFAULT_KEYS_SORT;
  }
  try {
    var parsed = JSON.parse(stored);
    if (parsed && typeof parsed.field === 'string' && (parsed.order === 'asc' || parsed.order === 'desc')) {
      return { field: parsed.field, order: parsed.order };
    }
  } catch (error) {}
  return DEFAULT_KEYS_SORT;
}

function writeStoredSort(sort) {
  if (sort && sort.field && (sort.order === 'asc' || sort.order === 'desc')) {
    writeStorage(null, 'localStorage', KEYS_SORT_STORAGE_KEY, JSON.stringify(sort));
  } else {
    writeStorage(null, 'localStorage', KEYS_SORT_STORAGE_KEY, '');
  }
}

var state = { sort: readStoredSort() };
if (!state.sort || state.sort.field !== 'last_seen' || state.sort.order !== 'desc') {
  console.error('initial sort should default to last_seen desc', state.sort);
  process.exit(1);
}

function toggleKeySort(field) {
  if (!state.sort || state.sort.field !== field) {
    state.sort = { field: field, order: 'desc' };
  } else if (state.sort.order === 'desc') {
    state.sort = { field: field, order: 'asc' };
  } else {
    state.sort = { field: 'last_seen', order: 'desc' };
  }
  writeStoredSort(state.sort);
}

// Test toggle cycle: desc -> asc -> default(last_seen desc)
toggleKeySort('requests');
if (!state.sort || state.sort.field !== 'requests' || state.sort.order !== 'desc') {
  console.error('first toggle should be requests desc', state.sort);
  process.exit(1);
}
if (readStoredSort().order !== 'desc') {
  console.error('storage should reflect requests desc');
  process.exit(1);
}
toggleKeySort('requests');
if (!state.sort || state.sort.field !== 'requests' || state.sort.order !== 'asc') {
  console.error('second toggle should be requests asc', state.sort);
  process.exit(1);
}
toggleKeySort('requests');
if (!state.sort || state.sort.field !== 'last_seen' || state.sort.order !== 'desc') {
  console.error('third toggle should reset to default last_seen desc', state.sort);
  process.exit(1);
}

// Test sorting function with sample entries
state.entries = [
  { last_seen: '2026-03-01T10:00:00Z', usage: { requests: 10, failed: 2, total: 500 } },
  { last_seen: '2026-03-03T12:00:00Z', usage: { requests: 50, failed: 0, total: 100 } },
  { last_seen: '', usage: { requests: 30, failed: 5, total: 1000 } }
];

function sortIndices(field, order) {
  var indices = [0, 1, 2];
  var isAsc = order === 'asc';
  indices.sort(function (a, b) {
    var itemA = state.entries[a] || {};
    var itemB = state.entries[b] || {};
    var valA = 0;
    var valB = 0;
    if (field === 'last_seen') {
      valA = itemA.last_seen ? new Date(itemA.last_seen).getTime() : 0;
      valB = itemB.last_seen ? new Date(itemB.last_seen).getTime() : 0;
    } else if (field === 'requests') {
      valA = (itemA.usage && itemA.usage.requests) || 0;
      valB = (itemB.usage && itemB.usage.requests) || 0;
    } else if (field === 'failed') {
      valA = (itemA.usage && itemA.usage.failed) || 0;
      valB = (itemB.usage && itemB.usage.failed) || 0;
    } else if (field === 'total') {
      valA = (itemA.usage && itemA.usage.total) || 0;
      valB = (itemB.usage && itemB.usage.total) || 0;
    }
    if (valA !== valB) {
      return isAsc ? (valA > valB ? 1 : -1) : (valA < valB ? 1 : -1);
    }
    return a - b;
  });
  return indices;
}

// Requests desc: idx 1 (50), idx 2 (30), idx 0 (10)
var rDesc = sortIndices('requests', 'desc');
if (rDesc.join(',') !== '1,2,0') {
  console.error('requests desc mismatch:', rDesc);
  process.exit(1);
}

// Failed desc: idx 2 (5), idx 0 (2), idx 1 (0)
var fDesc = sortIndices('failed', 'desc');
if (fDesc.join(',') !== '2,0,1') {
  console.error('failed desc mismatch:', fDesc);
  process.exit(1);
}

// Total desc: idx 2 (1000), idx 0 (500), idx 1 (100)
var tDesc = sortIndices('total', 'desc');
if (tDesc.join(',') !== '2,0,1') {
  console.error('total desc mismatch:', tDesc);
  process.exit(1);
}

// Last seen desc: idx 1 (2026-03-03), idx 0 (2026-03-01), idx 2 (empty -> 0)
var lsDesc = sortIndices('last_seen', 'desc');
if (lsDesc.join(',') !== '1,0,2') {
  console.error('last_seen desc mismatch:', lsDesc);
  process.exit(1);
}
`
	testScriptPath := filepath.Join(t.TempDir(), "test_sorting.js")
	if err := os.WriteFile(testScriptPath, []byte(testRunner), 0o600); err != nil {
		t.Fatalf("write test runner: %v", err)
	}
	cmd := exec.Command(nodePath, testScriptPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node test failed: %v\n%s", err, string(out))
	}
}

func TestPage_SettingsLayoutStructure(t *testing.T) {
	markup := settingsFeature.markup
	openDivs := strings.Count(markup, "<div")
	closeDivs := strings.Count(markup, "</div>")
	if openDivs != closeDivs {
		t.Fatalf("settings markup div tag mismatch: %d open vs %d close", openDivs, closeDivs)
	}
	openSections := strings.Count(markup, "<section")
	closeSections := strings.Count(markup, "</section>")
	if openSections != closeSections {
		t.Fatalf("settings markup section tag mismatch: %d open vs %d close", openSections, closeSections)
	}
	for _, token := range []string{
		"settings-layout",
		"settings-col-main",
		"settings-col-side",
		"settings-pricing-model-select",
		"settings-pricing-add",
		"settings-retention-input",
		"settings-cache-files",
	} {
		if !strings.Contains(markup, token) {
			t.Fatalf("settings markup missing %s", token)
		}
	}
}

func TestPage_PricingSelectSearchableAndSyncInputs(t *testing.T) {
	// 1. Verify components script supports searchable select
	for _, token := range []string{
		"isSearchable",
		"select-search-wrap",
		"select-search-input",
		"select-options-list",
		"select-empty",
	} {
		if !strings.Contains(templateScriptComponents, token) {
			t.Fatalf("templateScriptComponents missing searchable select token %q", token)
		}
	}

	// 2. Verify styles contain styling for search input and options container
	for _, token := range []string{
		".select-menu.has-search",
		".select-search-wrap",
		".select-search-input",
		".select-options-list",
	} {
		if !strings.Contains(templateStyleComponents, token) {
			t.Fatalf("templateStyleComponents missing select search style %q", token)
		}
	}

	// 3. Verify settings script initializes pricing select with searchable: true and syncPricingInputs
	script := settingsFeature.scripts
	for _, token := range []string{
		"syncPricingInputs",
		"searchable: true",
		"syncPricingInputs(selectedModel)",
		"syncPricingInputs(currentVal)",
	} {
		if !strings.Contains(script, token) {
			t.Fatalf("settings feature script missing pricing linkage token %q", token)
		}
	}

	// 4. Verify 3 decimal precision in pricing input, formatCostValue and syncPricingInputs
	for _, token := range []string{
		"toFixed(3)",
		"0.000",
		"Math.round(inVal * 1000) / 1000",
	} {
		if !strings.Contains(script, token) {
			t.Fatalf("settings feature script missing 3-decimal token %q", token)
		}
	}
	if !strings.Contains(keysFeature.scripts, "toFixed(3)") {
		t.Fatal("keys feature script missing toFixed(3) for formatCostValue")
	}

	// 5. Verify option.configured check icon in components and settings
	if !strings.Contains(templateScriptComponents, "select-option-check") {
		t.Fatal("components script missing select-option-check class")
	}
	if !strings.Contains(templateStyleComponents, ".select-option-check") {
		t.Fatal("components style missing .select-option-check rule")
	}
	for _, token := range []string{
		"buildPricingModelOptions",
		"refreshPricingModelOptions",
		"configured: Boolean(prices[m])",
	} {
		if !strings.Contains(script, token) {
			t.Fatalf("settings script missing configured option token %q", token)
		}
	}
}

func TestPage_PricingSelectMountsBeforeModelsResolve(t *testing.T) {
	block := regexp.MustCompile(`(?s)var pricingModelSelect = null;.*?\nfunction initPricingModelSelect\(.*?\n\}`).FindString(settingsFeature.scripts)
	if block == "" {
		t.Fatal("cannot find pricing model select block in settings script")
	}
	for _, token := range []string{"pricingLoadingOptions", "applyPricingModelOptions", "pricingModelsLoaded"} {
		if !strings.Contains(block, token) {
			t.Fatalf("pricing model select block missing %q", token)
		}
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping runtime JS evaluation test")
	}

	runner := `
var container = { id: 'settings-pricing-model-select' };
var mountCalls = 0;
var mounted = null;
function byId(id) { return id === 'settings-pricing-model-select' ? container : null; }
function t(key) { return key; }
function mountSelect(config) {
  mountCalls += 1;
  mounted = {
    value: config.value,
    opts: config.options,
    getValue: function () { return this.value; },
    setValue: function (next) { this.value = next; },
    setOptions: function (next) { this.opts = next; }
  };
  return mounted;
}
function syncPricingInputs() {}
var state = { availableModels: [], settings: null };
var resolveModels;
function loadAvailableModels() {
  return new Promise(function (resolve) { resolveModels = resolve; });
}
` + block + `
function checkMounted() {
  if (mountCalls !== 1) {
    console.error('select must mount once and stay mounted, mountCalls=' + mountCalls);
    process.exit(1);
  }
  if (!mounted.opts || mounted.opts.length !== 1 || mounted.opts[0].disabled !== true) {
    console.error('select must show a disabled loading placeholder before models resolve:', JSON.stringify(mounted.opts));
    process.exit(1);
  }
}

initPricingModelSelect();
checkMounted();
initPricingModelSelect();
checkMounted();
resolveModels(['b-model', 'a-model']);
setTimeout(function () {
  if (!mounted.opts || mounted.opts.length !== 2 || mounted.opts[0].value !== 'b-model' || mounted.opts[1].value !== 'a-model') {
    console.error('resolved models were not applied in place:', JSON.stringify(mounted.opts));
    process.exit(1);
  }
  if (mounted.value !== 'b-model') {
    console.error('select value was not synced to the first model:', mounted.value);
    process.exit(1);
  }
}, 0);
`
	cmd := exec.Command(nodePath, "-e", runner)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node test runner failed: %v, output: %s", err, string(output))
	}
}

func TestPage_ManagementKeyResolutionAndPersistence(t *testing.T) {
	script := extractPageScript(t)

	// Verify persistence writes to localStorage and sessionStorage under standard management_key
	for _, token := range []string{
		"writeStorage(window, 'localStorage', 'management_key', value)",
		"writeStorage(window, 'sessionStorage', 'management_key', value)",
		"writeStorage(window, 'localStorage', MANUAL_KEY_STORAGE, value)",
		"writeStorage(window, 'sessionStorage', MANUAL_KEY_STORAGE, value)",
		"extractOfficialKey",
		"extractPlainKey",
		"readPlainManagementKey",
		"readOfficialManagementKey",
	} {
		if !strings.Contains(script, token) {
			t.Fatalf("page script missing key persistence/resolution token %q", token)
		}
	}

	// Verify modal markup reflects updated title and hint
	for _, fragment := range []string{
		`id="key-modal-close"`,
		`data-i18n="key_modal.title"`,
		`data-i18n="key_modal.hint"`,
		`data-i18n="key_modal.save"`,
	} {
		if !strings.Contains(PageHTML, fragment) {
			t.Fatalf("PageHTML missing key modal element/attribute %q", fragment)
		}
	}

	// Execute JS evaluation in Node to verify extractOfficialKey and resolveManagementKey behavior
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping runtime JS evaluation test")
	}

	testRunner := `
var window = { location: { search: '' } };
global.window = window;
var mockLocalStorage = {};
var mockSessionStorage = {};
var state = { managementKey: '', authBlocked: false };
var HOST_AUTH_STORAGE_KEY = 'cli-proxy-auth';
var MANUAL_KEY_STORAGE = 'cpa-secret-manager-key';
var ENC_PREFIX = 'enc::v1::';
var STORAGE_SALT = 'cli-proxy-api-webui::secure-storage';

function hostWindow() { return null; }
function readStorage(source, kind, key) {
  if (kind === 'localStorage') return mockLocalStorage[key] || '';
  if (kind === 'sessionStorage') return mockSessionStorage[key] || '';
  return '';
}
function writeStorage(source, kind, key, value) {
  if (kind === 'localStorage') {
    if (value === '') delete mockLocalStorage[key];
    else mockLocalStorage[key] = value;
  }
  if (kind === 'sessionStorage') {
    if (value === '') delete mockSessionStorage[key];
    else mockSessionStorage[key] = value;
  }
  return true;
}
function normalizeKey(value) {
  if (typeof value !== 'string') return '';
  var trimmed = value.trim();
  if (trimmed.slice(0, 7).toLowerCase() === 'bearer ') trimmed = trimmed.slice(7).trim();
  return trimmed;
}
function decodeOfficialValue(raw) {
  return raw;
}
` + script[strings.Index(script, "function extractOfficialKey(raw) {"):strings.Index(script, "function readHostThemePreference() {")] + `

// 1. Test extractOfficialKey rejects non-JSON strings and JWTs
var sampleJWT = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U";
var extractedFromJWT = extractOfficialKey(sampleJWT);
if (extractedFromJWT !== '') {
  console.error('extractOfficialKey MUST reject JWT strings, got:', extractedFromJWT);
  process.exit(1);
}

// 2. Test extractOfficialKey accepts valid JSON
var validOfficialJSON = JSON.stringify({ state: { managementKey: 'sk-official-key' } });
var extractedValid = extractOfficialKey(validOfficialJSON);
if (extractedValid !== 'sk-official-key') {
  console.error('extractOfficialKey should parse valid JSON, got:', extractedValid);
  process.exit(1);
}

// 3. Test readPlainManagementKey reads localStorage['management_key']
mockLocalStorage['management_key'] = 'sk-persisted-key';
var resolved = resolveManagementKey();
if (resolved !== 'sk-persisted-key') {
  console.error('resolveManagementKey should pick up localStorage management_key, got:', resolved);
  process.exit(1);
}
`
	scriptPath := filepath.Join(t.TempDir(), "key_test.js")
	if err := os.WriteFile(scriptPath, []byte(testRunner), 0o600); err != nil {
		t.Fatalf("write key_test.js: %v", err)
	}
	if output, err := exec.Command(nodePath, scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("node key_test.js failed: %v\n%s", err, output)
	}
}

func TestPage_QuotaRuleFlexibilityContract(t *testing.T) {
	script := extractPageScript(t)

	// 1. Verify handleModeToggle does not block deactivating token or cost
	for _, fragment := range []string{
		"setQuotaModeActive('token', !isToken)",
		"setQuotaModeActive('cost', !isCost)",
	} {
		if !strings.Contains(script, fragment) {
			t.Fatalf("script is missing handleModeToggle flexibility fragment %q", fragment)
		}
	}

	// 2. Verify syncQuotaModeUI toggles windowRow and limitsRow based on isToken || isCost
	for _, fragment := range []string{
		"windowRow.hidden = !(isToken || isCost)",
		"limitsRow.hidden = !(isToken || isCost)",
		"'key_form.quota_model_only_hint'",
	} {
		if !strings.Contains(script, fragment) {
			t.Fatalf("script is missing syncQuotaModeUI flexibility fragment %q", fragment)
		}
	}

	// 3. Verify strategy fallback logic in saveQuotaForm
	for _, fragment := range []string{
		"var strategy = 'none'",
		"if (isCost && selectedModels.length === 0)",
		"if (!isToken && !isCost && selectedModels.length === 0)",
	} {
		if !strings.Contains(script, fragment) {
			t.Fatalf("script is missing saveQuotaForm fragment %q", fragment)
		}
	}

	// 4. Verify applyQuotaForm supports unmetered model-only rules
	if !strings.Contains(script, "quota.strategy === 'none'") {
		t.Fatal("applyQuotaForm should support strategy 'none' for model-only rules")
	}
}

func TestPage_PricingSuggestionContract(t *testing.T) {
	script := settingsFeature.scripts
	for _, token := range []string{
		"var PRICING_PATH = PLUGIN_BASE + '/pricing';",
		"var PRICING_REFRESH_PATH = PLUGIN_BASE + '/pricing/refresh';",
		"settings-pricing-suggest",
		"settings-pricing-offer-select",
		"settings-pricing-refresh-model",
		"settings-pricing-refresh",
		"settings-pricing-sync",
		"settings-pricing-meta",
		"loadPricingSuggestions",
		"syncPricingSuggestions",
		"refreshPricingSuggestions",
		"refreshCurrentPricing",
		"mergePricingSuggestions",
		"pricingOffersFor",
		"pricingPriceParts",
		"buildPricingOfferOptions",
		"applyPricingOffer",
		"labelParts",
		"trailingParts",
		"merge: true",
		"saveModelPrices(merge.prices",
		"refreshCacheFiles()",
		"settings.pricing_pending_update",
		"settings.pricing_pending_add",
		"var path = force ? PRICING_REFRESH_PATH : PRICING_PATH;",
		"bindClick('settings-pricing-sync', syncPricingSuggestions)",
		"bindClick('settings-pricing-refresh', refreshPricingSuggestions)",
		"bindClick('settings-pricing-refresh-model', refreshCurrentPricing)",
	} {
		if !strings.Contains(script, token) {
			t.Fatalf("settings script missing pricing suggestion token %q", token)
		}
	}
	for _, token := range []string{
		`id="settings-pricing-suggest"`,
		`id="settings-pricing-offer-select"`,
		`id="settings-pricing-refresh-model"`,
		`id="settings-pricing-refresh"`,
		`id="settings-pricing-sync"`,
		`id="settings-pricing-meta"`,
		`data-i18n="settings.pricing_sync"`,
	} {
		if !strings.Contains(PageHTML, token) {
			t.Fatalf("page markup missing pricing suggestion token %q", token)
		}
	}

	// Syncing merges reference prices into the saved set: an applied price that
	// still matches a listed offer is kept, a vanished applied offer falls back
	// to the nearest remaining offer, a model with no offer keeps its price, and
	// saved models absent from the reference are retained.
	mergeBlock := extractJSFunction(script, "mergePricingSuggestions")
	equalBlock := extractJSFunction(script, "pricingValuesEqual")
	roundBlock := extractJSFunction(script, "roundPricingValue")
	offersBlock := extractJSFunction(script, "pricingOffersFor")
	offerPriceBlock := extractJSFunction(script, "pricingOfferPrice")
	offerDistanceBlock := extractJSFunction(script, "pricingOfferDistance")
	nearestBlock := extractJSFunction(script, "nearestPricingOffer")
	if mergeBlock == "" || equalBlock == "" || roundBlock == "" || offersBlock == "" ||
		offerPriceBlock == "" || offerDistanceBlock == "" || nearestBlock == "" {
		t.Fatal("cannot find pricing merge helpers in settings script")
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping the merge runtime check")
	}
	runner := `
var state = { settings: { model_prices: {
  "gpt-4o": { input: 2.5, output: 10, cache: 1.25 },
  "keep-me": { input: 1, output: 2, cache: 0.5 },
  "changed": { input: 1, output: 1, cache: 0 },
  "same": { input: 3, output: 15, cache: 0.3 },
  "nearest": { input: 1, output: 2, cache: 0.5 },
  "orphan": { input: 7, output: 8, cache: 0.9 }
} } };
` + roundBlock + `
` + equalBlock + `
` + offersBlock + `
` + offerPriceBlock + `
` + offerDistanceBlock + `
` + nearestBlock + `
` + mergeBlock + `
var result = mergePricingSuggestions({ models: {
  "gpt-4o": { input: 2.5, output: 10, cache: 1.25, offers: [
    { provider: 'openai', input: 2.5, output: 10, cache: 1.25 }
  ] },
  "changed": { input: 2, output: 8, cache: 1, offers: [
    { provider: 'openai', input: 2, output: 8, cache: 1 }
  ] },
  "added": { input: 0.15, output: 0.6, cache: 0.075, offers: [
    { provider: 'openai', input: 0.15, output: 0.6, cache: 0.075 }
  ] },
  "same": { offers: [
    { provider: 'best', input: 4, output: 20, cache: 0.2 },
    { provider: 'same-price', input: 3, output: 15, cache: 0.3 }
  ] },
  "nearest": { offers: [
    { provider: 'far', input: 3, output: 4, cache: 1 },
    { provider: 'near', input: 1.5, output: 2.5, cache: 0.6 }
  ] },
  "orphan": { offers: [] }
}});
if (result.added !== 1 || result.updated !== 2 || result.unchanged !== 3) {
  console.error('merge counters:', JSON.stringify(result));
  process.exit(1);
}
if (!result.prices['keep-me']) {
  console.error('a saved model absent from the reference was deleted');
  process.exit(1);
}
if (result.prices['changed'].input !== 2 || result.prices['changed'].output !== 8) {
  console.error('a changed price was not updated:', JSON.stringify(result.prices['changed']));
  process.exit(1);
}
if (result.prices['added'].input !== 0.15 || result.prices['added'].cache !== 0.075) {
  console.error('a missing model was not added:', JSON.stringify(result.prices['added']));
  process.exit(1);
}
if (result.prices['gpt-4o'].input !== 2.5) {
  console.error('an identical price was not preserved:', JSON.stringify(result.prices['gpt-4o']));
  process.exit(1);
}
if (result.prices['same'].input !== 3 || result.prices['same'].cache !== 0.3) {
  console.error('a same-price offer did not preserve the applied price:', JSON.stringify(result.prices['same']));
  process.exit(1);
}
if (result.prices['nearest'].input !== 1.5 || result.prices['nearest'].output !== 2.5 ||
    result.prices['nearest'].cache !== 0.6) {
  console.error('the nearest remaining offer was not applied:', JSON.stringify(result.prices['nearest']));
  process.exit(1);
}
if (result.prices['orphan'].input !== 7 || result.prices['orphan'].cache !== 0.9) {
  console.error('a model without offers lost its saved price:', JSON.stringify(result.prices['orphan']));
  process.exit(1);
}
`
	cmd := exec.Command(nodePath, "-e", runner)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mergePricingSuggestions runtime check failed: %v\n%s", err, output)
	}

	// The reference row ranks every matched offer and marks the configured one.
	// The first option is the default selection and carries the best-match tag.
	offerBlocks := []string{
		extractJSFunction(script, "formatPricingValue"),
		equalBlock,
		extractJSFunction(script, "pricingOffersFor"),
		extractJSFunction(script, "pricingOfferPrices"),
		extractJSFunction(script, "pricingPriceParts"),
		extractJSFunction(script, "pricingOfferStatus"),
		extractJSFunction(script, "buildPricingOfferOptions"),
	}
	for _, block := range offerBlocks {
		if block == "" {
			t.Fatal("cannot find pricing offer helpers in settings script")
		}
	}
	offerRunner := `
var t = function (key) { return key; };
` + strings.Join(offerBlocks, "\n") + `
var offers = [
  { provider: 'google', model: 'gemini-3.5-flash', input: 0.3, output: 2.5, cache: 0.075 },
  { provider: 'reseller', model: 'gemini-3.5-flash-lite', input: 0.12, output: 0.5, cache: 0 }
];
var options = buildPricingOfferOptions(offers, { input: 0.3, output: 2.5, cache: 0.075 });
if (options.length !== 2) {
  console.error('option count:', options.length);
  process.exit(1);
}
if (options[0].value !== '0' || options[0].configured !== true) {
  console.error('the first offer should be selected and marked as applied:', JSON.stringify(options[0]));
  process.exit(1);
}
if (options[0].labelParts[0].className.indexOf('is-best') < 0) {
  console.error('the first offer is not marked as the best match:', JSON.stringify(options[0].labelParts));
  process.exit(1);
}
if (options[0].label.indexOf('Best match') >= 0 || options[0].labelParts.some(function (part) {
  return part.text.indexOf('Best match') >= 0;
})) {
  console.error('the best-match prefix label should not be rendered:', options[0].label);
  process.exit(1);
}
if (options[0].trailingParts[0].text !== '$0.300' ||
    options[0].trailingParts[2].text !== '$2.500' ||
    options[0].trailingParts[4].text !== '$0.075') {
  console.error('offer prices should be label-free:', JSON.stringify(options[0].trailingParts));
  process.exit(1);
}
if (options[0].label.indexOf('google · gemini-3.5-flash · $0.300 / $2.500 / $0.075') < 0) {
  console.error('the hover label is missing the full offer information:', options[0].label);
  process.exit(1);
}
if (options[0].triggerLabel.indexOf('settings.pricing_applied') < 0) {
  console.error('the applied status is missing from the trigger label:', options[0].triggerLabel);
  process.exit(1);
}
if (options[1].configured !== false || options[1].triggerLabel.indexOf('settings.pricing_pending_update') < 0) {
  console.error('an unapplied offer should show the pending status:', JSON.stringify(options[1]));
  process.exit(1);
}
if (pricingOffersFor({ offers: offers }).length !== 2) {
  console.error('the offer list was not used');
  process.exit(1);
}
if (pricingOffersFor({ model: 'gpt-4o', provider: 'openai', input: 1 }).length !== 1) {
  console.error('a legacy suggestion without offers should produce one option');
  process.exit(1);
}
`
	cmd = exec.Command(nodePath, "-e", offerRunner)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pricing offer options runtime check failed: %v\n%s", err, output)
	}
}

func extractJSFunction(script, name string) string {
	start := strings.Index(script, "function "+name+"(")
	if start < 0 {
		return ""
	}
	depth := 0
	started := false
	var quote byte
	escaped := false
	for index := start; index < len(script); index++ {
		ch := script[index]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '\'', '"':
			quote = ch
		case '{':
			depth++
			started = true
		case '}':
			if !started {
				continue
			}
			depth--
			if depth == 0 {
				return script[start : index+1]
			}
		}
	}
	return ""
}

func TestPage_ShellModalsTagBalance(t *testing.T) {
	// Line 61 of shellModals closes <div class="app"> from shellMarkupTemplate,
	// so PageHTML has exact balance.
	openDivs := strings.Count(PageHTML, "<div")
	closeDivs := strings.Count(PageHTML, "</div>")
	if openDivs != closeDivs {
		t.Fatalf("PageHTML div tag mismatch: %d open vs %d close", openDivs, closeDivs)
	}

	openForms := strings.Count(shellModals, "<form")
	closeForms := strings.Count(shellModals, "</form>")
	if openForms != closeForms {
		t.Fatalf("shellModals form tag mismatch: %d open vs %d close", openForms, closeForms)
	}

	// Specifically verify key-form-modal contains its actions inside .modal and form
	keyModalIdx := strings.Index(shellModals, `id="key-form-modal"`)
	if keyModalIdx == -1 {
		t.Fatal("shellModals missing key-form-modal")
	}
	confirmModalIdx := strings.Index(shellModals, `id="confirm-modal"`)
	keyModalSnippet := shellModals[keyModalIdx:confirmModalIdx]

	if strings.Count(keyModalSnippet, "<div") != strings.Count(keyModalSnippet, "</div>") {
		t.Fatalf("key-form-modal div tag mismatch: %d open vs %d close",
			strings.Count(keyModalSnippet, "<div"), strings.Count(keyModalSnippet, "</div>"))
	}
	if !strings.Contains(keyModalSnippet, `id="key-form-save"`) || !strings.Contains(keyModalSnippet, `id="key-form-cancel"`) {
		t.Fatal("key-form-modal must contain save and cancel buttons")
	}
}

func TestPage_ClearFailuresContract(t *testing.T) {
	for _, fragment := range []string{
		`id="failures-clear-toggle"`,
		`id="failures-clear-panel"`,
		`id="failures-clear-scope"`,
		`id="failures-clear-picker"`,
		`id="failures-clear-cancel"`,
		`id="failures-clear-exec"`,
		"FAILURES_CLEAR_PATH",
		"mode: 'past'",
	} {
		if !strings.Contains(PageHTML, fragment) {
			t.Fatalf("PageHTML is missing clear failures contract fragment %q", fragment)
		}
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping runtime JS evaluation test")
	}

	script := extractPageScript(t)
	mountFn := extractJSFunction(script, "mountDateTimePicker")
	if mountFn == "" {
		t.Fatal("could not extract mountDateTimePicker")
	}

	testRunner := `
var state = { language: 'zh-CN', selects: [], openDateTime: null };
function t(k) { return k; }
function iconMarkup() { return null; }
function makeEl(tag) {
  var el = {
    tagName: tag,
    children: [],
    attributes: {},
    className: '',
    textContent: '',
    hidden: false,
    disabled: false,
    value: '',
    style: { setProperty: function () {} },
    classList: {
      _set: {},
      add: function (c) { this._set[c] = true; },
      remove: function (c) { delete this._set[c]; },
      toggle: function (c, f) { if (f === undefined) { if (this._set[c]) delete this._set[c]; else this._set[c] = true; } else if (f) this._set[c] = true; else delete this._set[c]; },
      contains: function (c) { return !!this._set[c]; }
    },
    setAttribute: function (k, v) { this.attributes[k] = String(v); },
    getAttribute: function (k) { return this.attributes[k] || ''; },
    appendChild: function (c) { this.children.push(c); return c; },
    addEventListener: function (ev, fn) { this['_ev_' + ev] = fn; },
    contains: function () { return false; },
    focus: function () {},
    getBoundingClientRect: function () { return { left: 0, top: 0, bottom: 10, width: 100, height: 100 }; },
    querySelectorAll: function (sel) {
      if (sel === '.time-step') {
        return [makeEl('button'), makeEl('button')];
      }
      return [];
    }
  };
  return el;
}
var document = {
  body: makeEl('body'),
  createElement: makeEl,
  addEventListener: function () {}
};
var window = { innerWidth: 1200, innerHeight: 800, addEventListener: function () {} };
` + mountFn + `
var container = makeEl('div');
var picker = mountDateTimePicker({ container: container, mode: 'past', placeholderKey: 'failures.clear_placeholder' });
picker.open();
// Extract calendar cells appended to document.body popover
var popover = document.body.children[0];
var calendarWrap = popover.children[1];
var grid = calendarWrap.children[1];
var today = new Date();
var enabledPast = 0;
var disabledFuture = 0;
for (var i = 0; i < grid.children.length; i++) {
  var cell = grid.children[i];
  if (!cell.textContent) continue;
  var dayNum = Number(cell.textContent);
  if (dayNum <= today.getDate() && !cell.disabled) enabledPast++;
  if (dayNum > today.getDate() && cell.disabled) disabledFuture++;
}
if (enabledPast === 0) {
  throw new Error('expected past/today days to be enabled in past mode');
}
if (today.getDate() < 28 && disabledFuture === 0) {
  throw new Error('expected future days in current month to be disabled in past mode');
}
var pastISO = new Date(Date.now() - 3600000).toISOString();
picker.setValue(pastISO);
if (picker.getValue() !== pastISO) {
  throw new Error('expected setValue to persist ISO cutoff');
}
`
	cmd := exec.Command(nodePath, "-e", testRunner)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node execution failed: %v\noutput: %s", err, string(out))
	}
}

func TestPage_MultiSelectFilteredSelectAllAndDragOutsideGuard(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping runtime JS evaluation test")
	}

	script := extractPageScript(t)
	mountFn := extractJSFunction(script, "mountMultiSelect")
	if mountFn == "" {
		t.Fatal("could not extract mountMultiSelect")
	}
	closeFn := extractJSFunction(script, "closeOpenSelect")
	if closeFn == "" {
		t.Fatal("could not extract closeOpenSelect")
	}
	bindFn := extractJSFunction(script, "bindGlobalEvents")
	if bindFn == "" {
		t.Fatal("could not extract bindGlobalEvents")
	}

	testRunner := `
var state = { language: 'en-US', selects: [], openSelect: null };
function t(k) { return k; }
function tf(k) { return k; }
function iconMarkup() { return null; }
function byId() { return null; }
function bindClick() {}
function bindBackdrop() {}
function handleEscape() {}
function bindSubmit() {}
function toggleLanguage() {}
function openKeyModal() {}
function refreshAll() {}
function activateTab() {}
function closeKeyModal() {}
function saveManagementKey() {}
function saveKeyForm() {}
function generateKeyIntoForm() {}
function closeKeyForm() {}
function closeConfirm() {}
function acceptConfirm() {}
function bindKeysEvents() {}
function bindSettingsEvents() {}
function makeEl(tag) {
  var el = {
    tagName: tag,
    children: [],
    attributes: {},
    className: '',
    textContent: '',
    value: '',
    hidden: false,
    listeners: {},
    classList: {
      _set: {},
      add: function (c) { this._set[c] = true; },
      remove: function (c) { delete this._set[c]; },
      contains: function (c) { return !!this._set[c]; }
    },
    setAttribute: function (k, v) { this.attributes[k] = String(v); },
    getAttribute: function (k) { return this.attributes[k] || ''; },
    appendChild: function (c) { this.children.push(c); return c; },
    addEventListener: function (ev, fn) { this.listeners[ev] = fn; },
    dispatch: function (ev, payload) {
      if (this.listeners[ev]) {
        this.listeners[ev](payload || { stopPropagation: function () {}, preventDefault: function () {} });
      }
    },
    contains: function (target) {
      if (target === this) return true;
      for (var i = 0; i < this.children.length; i++) {
        if (this.children[i].contains && this.children[i].contains(target)) return true;
      }
      return false;
    },
    focus: function () {},
    getBoundingClientRect: function () { return { left: 0, top: 0, bottom: 10, width: 100, height: 100 }; }
  };
  return el;
}
var docListeners = {};
var winListeners = {};
var document = {
  body: makeEl('body'),
  createElement: makeEl,
  addEventListener: function (ev, fn) {
    docListeners[ev] = docListeners[ev] || [];
    docListeners[ev].push(fn);
  }
};
var window = {
  innerWidth: 1200,
  innerHeight: 800,
  addEventListener: function (ev, fn) {
    winListeners[ev] = winListeners[ev] || [];
    winListeners[ev].push(fn);
  }
};
` + mountFn + "\n" + closeFn + "\n" + bindFn + `
// 1. Verify filtered select-all only selects matching items.
var container = makeEl('div');
var ms = mountMultiSelect({
  container: container,
  items: [
    { value: 'claude-3-5-sonnet' },
    { value: 'gpt-4o' },
    { value: 'claude-3-opus' }
  ],
  selected: []
});
var menu = container.children[1];
var searchWrap = menu.children[0];
var searchInput = searchWrap.children[0];
var bar = menu.children[1];
var barActions = bar.children[1];
var selectAllBtn = barActions.children[0];

searchInput.value = 'claude';
searchInput.dispatch('input');
selectAllBtn.dispatch('click');
var selectedAfterClaude = ms.getSelected();
if (JSON.stringify(selectedAfterClaude) !== JSON.stringify(['claude-3-5-sonnet', 'claude-3-opus'])) {
  throw new Error('expected only filtered claude models selected, got: ' + JSON.stringify(selectedAfterClaude));
}

searchInput.value = 'gpt';
searchInput.dispatch('input');
selectAllBtn.dispatch('click');
var selectedAfterGpt = ms.getSelected();
if (JSON.stringify(selectedAfterGpt) !== JSON.stringify(['claude-3-5-sonnet', 'gpt-4o', 'claude-3-opus'])) {
  throw new Error('expected previous selection preserved plus filtered gpt model, got: ' + JSON.stringify(selectedAfterGpt));
}

// 2. Verify drag starting inside openSelect and releasing outside does not close the menu.
bindGlobalEvents();
var closedCount = 0;
var openContainer = makeEl('div');
var insideNode = makeEl('input');
var outsideNode = makeEl('div');
openContainer.appendChild(insideNode);
state.openSelect = {
  element: openContainer,
  close: function () { closedCount++; }
};
function emitDoc(ev, target) {
  var list = docListeners[ev] || [];
  for (var i = 0; i < list.length; i++) {
    list[i]({ target: target });
  }
}
emitDoc('mousedown', insideNode);
emitDoc('mouseup', outsideNode);
emitDoc('click', outsideNode);
if (closedCount !== 0) {
  throw new Error('expected drag from inside to outside not to close openSelect, closedCount=' + closedCount);
}

setTimeout(function () {
  emitDoc('mousedown', outsideNode);
  emitDoc('mouseup', outsideNode);
  emitDoc('click', outsideNode);
  if (closedCount !== 1) {
    throw new Error('expected click outside openSelect to close it, closedCount=' + closedCount);
  }
}, 10);
`
	cmd := exec.Command(nodePath, "-e", testRunner)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node execution failed: %v\noutput: %s", err, string(out))
	}
}

func TestPage_FailureMessageFormattingAndEntityDecode(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping runtime JS evaluation test")
	}

	script := extractPageScript(t)
	decodeFn := extractJSFunction(script, "decodeHTMLText")
	decodeValFn := extractJSFunction(script, "decodeHTMLInValue")
	formatFn := extractJSFunction(script, "formatFailureMessage")
	if decodeFn == "" || decodeValFn == "" || formatFn == "" {
		t.Fatalf("missing failure message formatter functions (decode=%v value=%v format=%v)", decodeFn != "", decodeValFn != "", formatFn != "")
	}

	testRunner := decodeFn + "\n" + decodeValFn + "\n" + formatFn + `
function assertEq(name, got, want) {
  if (got !== want) {
    throw new Error(name + ': got ' + JSON.stringify(got) + ', want ' + JSON.stringify(want));
  }
}

// 1. HTML-escaped JSON (like &#34; from host) formats cleanly with double quotes.
assertEq(
  'escaped-json',
  formatFailureMessage('{\n  &#34;error&#34;: {\n    &#34;code&#34;: 429,\n    &#34;message&#34;: &#34;Resource has been exhausted (e.g. check quota).&#34;,\n    &#34;status&#34;: &#34;RESOURCE_EXHAUSTED&#34;\n  }\n}'),
  '{\n  "error": {\n    "code": 429,\n    "message": "Resource has been exhausted (e.g. check quota).",\n    "status": "RESOURCE_EXHAUSTED"\n  }\n}'
);

// 2. Double-escaped JSON is also decoded and pretty-printed.
assertEq(
  'double-escaped-json',
  formatFailureMessage('{&amp;#34;error&amp;#34;:{&amp;#34;code&amp;#34;:429}}'),
  '{\n  "error": {\n    "code": 429\n  }\n}'
);

// 3. Plain text error containing &#34; is decoded without touching URL query parameters.
assertEq(
  'escaped-text',
  formatFailureMessage('Post &#34;https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse&#34;: context canceled'),
  'Post "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse": context canceled'
);

// 4. Truncated HTML-escaped JSON falls back to readable decoded text.
assertEq(
  'truncated-escaped-json',
  formatFailureMessage('{&#34;error&#34;:{&#34;message&#34;:&#34;truncated…'),
  '{"error":{"message":"truncated…'
);

// 5. Valid JSON whose string values carry HTML entities decodes cleanly without breaking JSON escaping.
assertEq(
  'valid-json-nested-entities',
  formatFailureMessage('{"error":{"message":"Post &#34;https://example.com&#34;: failed"}}'),
  '{\n  "error": {\n    "message": "Post \\"https://example.com\\": failed"\n  }\n}'
);
`
	cmd := exec.Command(nodePath, "-e", testRunner)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node execution failed: %v\noutput: %s", err, string(out))
	}
}

func TestPage_HomepageAndCostModeTriggerModelDiscovery(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping runtime JS evaluation test")
	}

	script := extractPageScript(t)
	needed := []string{
		"refreshAll",
		"refreshKeys",
		"loadKeys",
		"loadAvailableModels",
		"isModelMissingFromHost",
		"normalizeModelName",
		"renderModelsSelection",
		"updateMissingModelsAlert",
		"modelOptionItems",
	}
	var blocks []string
	for _, name := range needed {
		fn := extractJSFunction(script, name)
		if fn == "" {
			t.Fatalf("missing JS function %s", name)
		}
		blocks = append(blocks, fn)
	}

	testRunner := `
var thinkingModelSuffixes = ['-minimal', '-low', '-medium', '-high', '-xhigh', '-none', '-off', '-auto', '-max', '-tiered'];
var modelMultiSelect = null;
var modelMultiToken = 0;
var renderKeysCalls = 0;
var hostModelsCalls = 0;
var costMode = false;
var currentHostModels = ['gpt-4o'];
var currentHostKeys = ['sk-alpha'];
var elements = {
  'key-form-models-container': { innerHTML: '' },
  'key-form-quota-no-priced-alert': { hidden: false },
  'key-form-quota-missing-models-alert': { hidden: true },
  'key-form-quota-missing-models-text': { textContent: '' }
};
var state = {
  availableModels: [],
  availableModelsLoaded: false,
  availableModelsPending: null,
  modelsGeneration: 0,
  keys: [],
  entries: [],
  settings: null,
  lastKeysSignature: null,
  busy: false,
  pendingRefresh: null,
  authBlocked: false
};
var KEYS_PATH = '/v0/management/api-keys';
var SETTINGS_PATH = '/v0/management/plugins/p/settings';
function byId(id) { return elements[id] || null; }
function t(k) { return k; }
function tf(k, vars) { return k + ':' + JSON.stringify(vars); }
function setKeysLoading() {}
function setRefreshLoading() {}
function setStatus() {}
function showToast() {}
function initDateRange() {}
function isCostModeActive() { return costMode; }
function readSelectedModels() { return modelMultiSelect ? modelMultiSelect.getSelected() : []; }
function mountMultiSelect(cfg) {
  return {
    items: cfg.items,
    selected: cfg.selected.slice(),
    getSelected: function () { return this.selected.slice(); }
  };
}
function formatCostValue(v) { return '$' + Number(v || 0).toFixed(3); }
function syncDeletedModelPrices() {}
function apiFetch(path) {
  if (path === KEYS_PATH) {
    return Promise.resolve({ 'api-keys': currentHostKeys.slice() });
  }
  return Promise.resolve({});
}
function loadEntries() {
  state.entries = state.keys.map(function () {
    return { quota: { enabled: true, allowed_models: ['gpt-4o', 'retired-model'] } };
  });
  return Promise.resolve();
}
function loadSettings() {
  state.settings = { model_prices: { 'gpt-4o': { input: 1, output: 2, cache: 0.5 }, 'retired-model': { input: 1, output: 2, cache: 0.5 } } };
  return Promise.resolve();
}
function renderKeys() {
  renderKeysCalls += 1;
}
function fetchHostModels() {
  hostModelsCalls += 1;
  return Promise.resolve(currentHostModels.slice());
}
` + strings.Join(blocks, "\n") + `
async function main() {
  // 1. Initial homepage load must fetch host models and flag deleted models immediately.
  await refreshAll({ silent: true });
  await new Promise(function (r) { setTimeout(r, 10); });
  if (hostModelsCalls !== 1 || !state.availableModelsLoaded) {
    throw new Error('expected initial refreshAll to load available models once, calls=' + hostModelsCalls + ' loaded=' + state.availableModelsLoaded);
  }
  if (!isModelMissingFromHost('retired-model') || isModelMissingFromHost('gpt-4o')) {
    throw new Error('expected retired-model flagged missing on homepage');
  }
  if (renderKeysCalls < 2) {
    throw new Error('expected renderKeys re-run after host models resolve, got ' + renderKeysCalls);
  }

  // 2. When keys change on refreshKeys, availableModelsLoaded must reset before re-fetching.
  currentHostKeys = ['sk-beta'];
  currentHostModels = ['gpt-4o', 'retired-model'];
  await refreshKeys({ silent: true });
  await new Promise(function (r) { setTimeout(r, 10); });
  if (hostModelsCalls !== 2 || !state.availableModelsLoaded) {
    throw new Error('expected refreshKeys with keysChanged to reload available models, calls=' + hostModelsCalls);
  }
  if (isModelMissingFromHost('retired-model')) {
    throw new Error('expected refreshed model catalog to include retired-model');
  }

  // 3. Cost-mode renderModelsSelection must still trigger model discovery when unloaded.
  state.availableModels = [];
  state.availableModelsLoaded = false;
  currentHostModels = ['gpt-4o'];
  costMode = true;
  renderModelsSelection(['gpt-4o', 'retired-model']);
  await new Promise(function (r) { setTimeout(r, 10); });
  if (hostModelsCalls !== 3 || !state.availableModelsLoaded) {
    throw new Error('expected cost-mode renderModelsSelection to load available models, calls=' + hostModelsCalls);
  }
  if (elements['key-form-quota-missing-models-alert'].hidden !== false) {
    throw new Error('expected missing models alert visible in cost mode after models resolve');
  }
  var retiredItem = modelMultiSelect.items.find(function (it) { return it.value === 'retired-model'; });
  if (!retiredItem || !retiredItem.tags || !retiredItem.tags.some(function (tag) { return tag.text === 'key_form.model_missing_tag'; })) {
    throw new Error('expected retired-model option tagged missing in cost mode: ' + JSON.stringify(retiredItem));
  }
}
main().catch(function (err) {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodePath, "-e", testRunner)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node execution failed: %v\noutput: %s", err, string(out))
	}
}
