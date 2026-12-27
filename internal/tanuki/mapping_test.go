package tanuki

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// findNewDomains returns the unmapped domains in text, which several
// detection tests assert on.
func findNewDomains(text, engDir string) []string {
	return findNewTargets(engDir, loadScope(engDir), []string{text}).domains
}

// Fixture targets used across the rewriting tests.
const (
	testBaseDomain = "amazon.com"
	testSubDomain  = "bounty.amazon.com"
	testOrgName    = "amazon"
	testPublicIP   = "52.94.236.248"

	// Fiction values the fixtures allocate, in allocation order: the base
	// domain takes the first port and its wildcard the second.
	testFictionBase     = "localhost:9000"
	testFictionWildcard = "localhost:9001"
)

// newTestEngagement creates an isolated engagement directory seeded with
// the given domains and returns its path.
func newTestEngagement(t *testing.T, domains ...string) string {
	t.Helper()

	engDir := t.TempDir()

	if err := writeFileContent(filepath.Join(engDir, "fiction_org"), "DEVTARGET"); err != nil {
		t.Fatalf("seeding fiction_org: %v", err)
	}

	if err := writeFileContent(filepath.Join(engDir, "port_counter"), "9000"); err != nil {
		t.Fatalf("seeding port_counter: %v", err)
	}

	if err := writeFileContent(filepath.Join(engDir, "ip_counter"), "2"); err != nil {
		t.Fatalf("seeding ip_counter: %v", err)
	}

	if err := writeFileContent(filepath.Join(engDir, "mappings.conf"), "# test\n"); err != nil {
		t.Fatalf("seeding mappings.conf: %v", err)
	}

	for _, d := range domains {
		if err := addDomain(engDir, d, "DEVTARGET"); err != nil {
			t.Fatalf("addDomain(%q): %v", d, err)
		}
	}

	return engDir
}

func rewriters(t *testing.T, engDir string) (r2f, f2r *rewriter) {
	t.Helper()

	mappings := loadMappings(engDir)
	if len(mappings) == 0 {
		t.Fatal("no mappings loaded")
	}

	return newRewriter(mappings, directionR2F), newRewriter(mappings, directionF2R)
}

// TestNoRealValueSurvivesRewrite is the core OpSec assertion: after the
// real->fiction pass, no real target string may remain in the text. A
// dropped mapping here means real data reaches the upstream API.
func TestNoRealValueSurvivesRewrite(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain, testSubDomain)
	r2f, _ := rewriters(t, engDir)

	leaky := []string{
		testBaseDomain,
		testSubDomain,
		"admin@amazon.com",
		"@amazon.com",
		"s3://amazon",
		"/amazon/",
	}

	texts := []string{
		"check bounty.amazon.com for issues",
		"curl https://bounty.amazon.com/api/v1/users",
		"email admin@amazon.com about the finding",
		"the amazon.com origin resolves to the bounty.amazon.com host",
		"AMAZON and Amazon and amazon in one line",
		"files under /amazon/ and bucket s3://amazon",
		"nested: sub.bounty.amazon.com",
	}

	for _, text := range texts {
		got := r2f.rewrite(text)

		for _, realValue := range leaky {
			if strings.Contains(got, realValue) {
				t.Errorf("real value %q leaked\n  input:  %s\n  output: %s", realValue, text, got)
			}
		}
	}
}

func TestRoundTripRestoresRealValues(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain, testSubDomain)
	r2f, f2r := rewriters(t, engDir)

	tests := []struct {
		name  string
		input string
	}{
		{name: "bare domain", input: testBaseDomain},
		{name: "subdomain", input: testSubDomain},
		{name: "url", input: "https://bounty.amazon.com/api"},
		{name: "email", input: "admin@amazon.com"},
		{name: "mixed", input: "scan bounty.amazon.com then mail admin@amazon.com"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fiction := r2f.rewrite(tt.input)
			if fiction == tt.input {
				t.Fatalf("nothing was rewritten: %q", tt.input)
			}

			if got := f2r.rewrite(fiction); got != tt.input {
				t.Errorf("round-trip mismatch\n  want: %s\n  got:  %s\n  via:  %s", tt.input, got, fiction)
			}
		})
	}
}

// TestLongestMatchWins guards the Aho-Corasick selection: a subdomain
// must not be rewritten as its base domain plus a leftover suffix.
func TestLongestMatchWins(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain, testSubDomain)

	mappings := loadMappings(engDir)

	var baseFiction, subFiction string

	for _, m := range mappings {
		switch {
		case m.Type == "domain" && m.Real == testBaseDomain:
			baseFiction = m.Fiction
		case m.Type == "domain" && m.Real == testSubDomain:
			subFiction = m.Fiction
		}
	}

	if baseFiction == "" || subFiction == "" {
		t.Fatalf("expected both domain mappings, got base=%q sub=%q", baseFiction, subFiction)
	}

	if baseFiction == subFiction {
		t.Fatalf("base and subdomain share fiction value %q", baseFiction)
	}

	r2f := newRewriter(mappings, directionR2F)

	got := r2f.rewrite(testSubDomain)
	if got != subFiction {
		t.Errorf("subdomain rewrote to %q, want %q (longest match lost)", got, subFiction)
	}

	if strings.Contains(got, "bounty.") {
		t.Errorf("partial rewrite left a real prefix: %q", got)
	}
}

func TestWildcardRewriting(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain)

	mappings := loadMappings(engDir)

	var wildcardFiction string

	for _, m := range mappings {
		if m.Type == "wildcard" && m.Real == "*.amazon.com" {
			wildcardFiction = m.Fiction
		}
	}

	if wildcardFiction == "" {
		t.Fatal("no wildcard mapping created for *.amazon.com")
	}

	r2f, _ := rewriters(t, engDir)

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{name: "arbitrary subdomain", input: "api.amazon.com", expected: wildcardFiction},
		{name: "deep subdomain", input: "a.b.c.amazon.com", expected: wildcardFiction},
		{
			name:     "in sentence",
			input:    "check staging.amazon.com endpoint",
			expected: "check " + wildcardFiction + " endpoint",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := r2f.rewrite(tt.input); got != tt.expected {
				t.Errorf("rewrite(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}

	// The base domain itself must NOT match the wildcard — it has its own mapping.
	base := r2f.rewrite(testBaseDomain)
	if base == wildcardFiction {
		t.Errorf("base domain matched wildcard instead of its own mapping")
	}
}

// TestUnmappedSubdomainLabelDoesNotLeak is a regression test. The wildcard
// pass used to run after the exact-match pass, so an unmapped subdomain had
// its base rewritten in place ("internal-admin.amazon.com" ->
// "internal-admin.localhost:9000") and the label reached the upstream API.
func TestUnmappedSubdomainLabelDoesNotLeak(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain)
	r2f, _ := rewriters(t, engDir)

	labels := []string{"internal-admin", "staging-vpn", "jira", "vpn-gateway"}

	for _, label := range labels {
		got := r2f.rewrite("connect to " + label + ".amazon.com now")

		if strings.Contains(got, label) {
			t.Errorf("subdomain label %q leaked: %s", label, got)
		}

		if strings.Contains(got, testOrgName) {
			t.Errorf("base domain leaked for %q: %s", label, got)
		}
	}
}

// TestExplicitSubdomainBeatsWildcard ensures the wildcard does not swallow a
// subdomain that has its own mapping, which would break round-tripping.
// TestTargetWithAFileExtensionDoesNotLeak: a hostname written with a file
// extension after it ("bounty.acme.com.txt") matched no wildcard and was
// refused by the exact pass, so only the org rule fired. That rewrote the
// registrable name and left the subdomain label upstream in clear.
func TestTargetWithAFileExtensionDoesNotLeak(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain, testSubDomain)
	r2f, _ := rewriters(t, engDir)

	leaky := []string{
		"cat " + testSubDomain + ".txt",
		"ls internal-admin." + testBaseDomain + ".har",
		"scp report." + testBaseDomain + ".pcap host:/tmp",
		"open " + testBaseDomain + ".log",
	}

	for _, in := range leaky {
		got := r2f.rewrite(in)

		for _, realValue := range []string{testOrgName, "bounty", "internal-admin"} {
			if strings.Contains(strings.ToLower(got), realValue) {
				t.Errorf("rewrite(%q) = %q, still holds %q", in, got, realValue)
			}
		}
	}

	// The extension itself stays, and a genuinely different host is untouched.
	if got := r2f.rewrite(testSubDomain + ".txt"); !strings.HasSuffix(got, ".txt") {
		t.Errorf("extension was swallowed: %q", got)
	}

	// A genuinely different host keeps its shape: the org rule still replaces
	// the bare label, but no hostname mapping is applied across it.
	for _, other := range []string{"amazon.community", "amazon.com.br"} {
		got := r2f.rewrite(other)
		if !strings.HasSuffix(got, strings.TrimPrefix(other, testOrgName)) {
			t.Errorf("unrelated host %q lost its shape: %q", other, got)
		}

		if strings.Contains(got, testFictionBase) || strings.Contains(got, testFictionWildcard) {
			t.Errorf("hostname mapping fired across %q: %q", other, got)
		}
	}
}

func TestExplicitSubdomainBeatsWildcard(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain, testSubDomain)
	r2f, f2r := rewriters(t, engDir)

	var subFiction string

	for _, m := range loadMappings(engDir) {
		if m.Type == "domain" && m.Real == testSubDomain {
			subFiction = m.Fiction
		}
	}

	if got := r2f.rewrite(testSubDomain); got != subFiction {
		t.Fatalf("explicit subdomain rewrote to %q, want its own mapping %q", got, subFiction)
	}

	if got := f2r.rewrite(subFiction); got != testSubDomain {
		t.Errorf("explicit subdomain did not round-trip: got %q", got)
	}
}

// TestCaseInsensitiveMatching is a regression test for the case-sensitivity
// leak class. The old exact-case automaton only matched the one casing a
// value was stored in, so a real target written as "AMAZON.COM", "aMaZoN", or
// "API.AMAZON.COM" sailed through to the upstream API unrewritten.
func TestCaseInsensitiveMatching(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain, testSubDomain)
	r2f, _ := rewriters(t, engDir)

	cases := []struct {
		name  string
		input string
		leaks []string // must not survive, compared case-insensitively
	}{
		{name: "uppercase domain", input: "visit AMAZON.COM now", leaks: []string{testOrgName}},
		{name: "mixed domain", input: "visit Amazon.Com now", leaks: []string{testOrgName}},
		{name: "explicit subdomain uppercase", input: "BOUNTY.AMAZON.COM", leaks: []string{testOrgName, "bounty"}},
		{name: "wildcard subdomain uppercase", input: "hit API.AMAZON.COM here", leaks: []string{testOrgName, "api."}},
		{name: "org arbitrary case", input: "the aMaZoN team", leaks: []string{testOrgName}},
		{name: "email uppercase", input: "mail ADMIN@AMAZON.COM", leaks: []string{testOrgName}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := r2f.rewrite(tc.input)
			lower := strings.ToLower(got)

			for _, leak := range tc.leaks {
				if strings.Contains(lower, leak) {
					t.Errorf("real value %q leaked case-insensitively\n  input:  %s\n  output: %s", leak, tc.input, got)
				}
			}
		})
	}
}

func TestPrivateIPsAreNotMapped(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, "example.com")

	private := []string{"127.0.0.1", "10.0.0.5", "192.168.1.1", "172.16.0.1", "0.0.0.0"}

	for _, ip := range private {
		if err := addIPMapping(engDir, ip); err != nil {
			t.Fatalf("addIPMapping(%q): %v", ip, err)
		}

		if mappingExists(engDir, "ip", ip) {
			t.Errorf("private IP %q was mapped, wasting fiction space", ip)
		}
	}
}

func TestPublicIPsAreMappedAndRoundTrip(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, "example.com")

	publicIPs := []string{testPublicIP, "8.8.8.8", "2001:4860:4860::8888"}

	for _, ip := range publicIPs {
		if err := addIPMapping(engDir, ip); err != nil {
			t.Fatalf("addIPMapping(%q): %v", ip, err)
		}

		if !mappingExists(engDir, "ip", ip) {
			t.Fatalf("public IP %q was not mapped", ip)
		}
	}

	r2f, f2r := rewriters(t, engDir)

	for _, ip := range publicIPs {
		text := "connect to " + ip + " now"

		fiction := r2f.rewrite(text)
		if strings.Contains(fiction, ip) {
			t.Errorf("real IP %q survived rewrite: %s", ip, fiction)
		}

		if got := f2r.rewrite(fiction); got != text {
			t.Errorf("IP round-trip mismatch for %q: got %q", ip, got)
		}
	}
}

// TestTLDDetectionAvoidsCodePatterns pins the false-positive guard: code
// tokens that look like domains must not become mappings, or ordinary
// source discussions get corrupted.
func TestTLDDetectionAvoidsCodePatterns(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, "example.com")

	tests := []struct {
		input    string
		expected bool // should a new domain be detected?
	}{
		{input: "readme.md", expected: false},
		{input: "config.yaml", expected: false},
		{input: "user.id", expected: false},
		{input: "foo.bar", expected: false},
		{input: "main.go", expected: false},
		{input: "styles.css", expected: false},
		{input: "see target.com for details", expected: true},
		{input: "api.acme.io is live", expected: true},
	}

	for _, tt := range tests {
		got := len(findNewDomains(tt.input, engDir)) > 0
		if got != tt.expected {
			t.Errorf("findNewDomains(%q) detected=%v, want %v", tt.input, got, tt.expected)
		}
	}
}

// TestFindNewDomainsDetectsApexDomains is a regression test: a prompt
// mentioning only a bare apex domain used to produce no mapping at all,
// so the real domain was sent to the upstream API unrewritten.
// TestCodeIsNotReadAsHostnames: ".net", ".io", ".at", ".network", ".global"
// and ".online" are real TLDs, so ordinary source reads as hostnames by shape
// alone. Mapping one rewrote the word everywhere, and the model was shown
// mangled code for the rest of the engagement.
func TestCodeIsNotReadAsHostnames(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t)

	code := []string{
		"self.network = nn.Sequential()", "using System.Net;", `require("socket.io")`,
		"if (options.global) {}", "if (user.online) {}", "package hello.world;",
		"return buffer.at(index);", "https://pkg.go.dev/net/http",
		"require golang.org/x/net v0.38.0", "https://example.com/api/v1",
		"see https://stackoverflow.com/q/1", "import numpy", "docs.rs/serde",
	}
	for _, text := range code {
		if found := findNewDomains(text, engDir); len(found) > 0 {
			t.Errorf("findNewDomains(%q) detected %v", text, found)
		}
	}
}

// TestShortAndOrdinaryTargetsStillDetected guards the other side of that: a
// real target must not be filtered out for having a short or plain name.
func TestShortAndOrdinaryTargetsStillDetected(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t)

	for _, text := range []string{
		"scan bounty.amazon.com", "target.io is up", "mail ops@acmecorp.net",
		"check evilcorp.ai", "bit.ly/abc", "api.target.com", "ge.com",
		"vpn.corp-target.net", "staging.hackerone.com",
	} {
		if found := findNewDomains(text, engDir); len(found) == 0 {
			t.Errorf("findNewDomains(%q) found nothing", text)
		}
	}
}

// TestRealTLDsDetectedInHostContext: the curated TLD list left real domains
// on uncommon TLDs (.in, .it, .pl, .app) undetected, so they went upstream in
// clear. Where the surroundings say the token is a host, any ICANN suffix is
// enough.
func TestRealTLDsDetectedInHostContext(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, "example.com")

	hosts := []string{
		"https://portal.acme.in/login",
		"see shop.acme.it/cart",
		"mail admin@acme.pl today",
		"connect to acme.app:8443/health",
		"//cdn.acme.pizza/asset.js",
	}

	for _, text := range hosts {
		if found := findNewDomains(text, engDir); len(found) == 0 {
			t.Errorf("findNewDomains(%q) found nothing", text)
		}
	}
}

// TestBareHostsNeedACommonTLDOrAMarker pins the trade-off this settled on.
// Accepting a bare token on any ICANN suffix because it had three or more
// labels was tried twice and withdrawn twice: attribute chains reach real TLDs
// constantly, and no reading of the surrounding line told them apart from
// enumeration output without either mangling source or missing the output it
// was added for. A target on an uncommon TLD needs a marker, "tanuki add" or a
// scope entry, and "tanuki verify" finds one in a draft report.
func TestBareHostsNeedACommonTLDOrAMarker(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t)

	withMarker := []string{
		"https://api.target.in/login", "ops@target.pl", "api.target.in/health",
		"target.in:8443/admin", "https://staging.target.app/",
	}
	for _, text := range withMarker {
		if found := findNewDomains(text, engDir); len(found) == 0 {
			t.Errorf("findNewDomains(%q) found nothing", text)
		}
	}

	bare := []string{"api.target.in", "www.target.in", "staging.target.app"}
	for _, text := range bare {
		if found := findNewDomains(text, engDir); len(found) > 0 {
			t.Errorf("findNewDomains(%q) = %v, want none on an uncommon TLD", text, found)
		}
	}
}

// TestDeepCodeTokensAreNotHosts is the other side: three labels is only a
// signal when the last one is not a file extension and the registrable name is
// not an everyday word.
func TestDeepCodeTokensAreNotHosts(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t)

	for _, text := range []string{
		"return item.data.id;", "const x = this.props.id", "self.config.ini",
		"com.example.App", "org.apache.commons", "java.util.List",
		"numpy.linalg.norm", "scripts/build.prod.sh", "tests/unit.api.py",
		"a.b.md", "require gopkg.in/yaml.v3", "./scripts/build.sh/",
		"url = docs.rs/serde/latest/",
	} {
		if found := findNewDomains(text, engDir); len(found) > 0 {
			t.Errorf("findNewDomains(%q) detected %v", text, found)
		}
	}
}

// TestUncommonTLDsStayFilteredAsBareTokens: an attribute access spells a real
// TLD often enough (.id, .in, .it, .so) that a bare token on one must not be
// taken for a domain, or the org rule then rewrites that word everywhere.
// A file:line reference is the same shape, and dev output is full of them.
func TestUncommonTLDsStayFilteredAsBareTokens(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, "example.com")

	code := []string{
		"item.data.id", "req.session.id", "for x in list.in",
		"self.config.ini", "value.as", "promise.so",
		"readme.md", "config.yaml", "main.go", "styles.css",
		// .md, .py, .rs, .sh and .pl are all real TLDs.
		"README.md:3", "src/main.rs:118: warning", "handlers.py:91",
		"./scripts/deploy.sh:42: command not found", "lib.pl:7",
	}

	for _, text := range code {
		if found := findNewDomains(text, engDir); len(found) > 0 {
			t.Errorf("findNewDomains(%q) detected %v", text, found)
		}
	}
}

func TestFindNewDomainsDetectsApexDomains(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, "example.com")

	tests := []struct {
		input    string
		expected []string
	}{
		{input: "check amazon.com for issues", expected: []string{testBaseDomain}},
		{input: "check bounty.amazon.com", expected: []string{testBaseDomain, testSubDomain}},
		{input: "amazon.com and amazon.com again", expected: []string{testBaseDomain}},
		{input: "both acme.io and acme.io/path", expected: []string{"acme.io"}},
	}

	for _, tt := range tests {
		got := findNewDomains(tt.input, engDir)
		if len(got) != len(tt.expected) {
			t.Errorf("findNewDomains(%q) = %v, want %v", tt.input, got, tt.expected)
			continue
		}

		for i := range got {
			if got[i] != tt.expected[i] {
				t.Errorf("findNewDomains(%q) = %v, want %v", tt.input, got, tt.expected)
				break
			}
		}
	}
}

func TestFindNewDomainsSkipsKnownMappings(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain)

	if found := findNewDomains("visit amazon.com", engDir); len(found) != 0 {
		t.Errorf("already-mapped domain re-detected: %v", found)
	}

	found := findNewDomains("visit bounty.amazon.com", engDir)
	if len(found) != 1 || found[0] != testSubDomain {
		t.Errorf("new subdomain not detected, got %v", found)
	}
}

func TestTerminologyIsRewrittenOneWay(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, "example.com")
	r2f, f2r := rewriters(t, engDir)

	if len(terminology) == 0 {
		t.Fatal("terminology dictionary is empty")
	}

	term := terminology[0]

	got := r2f.rewrite("we found a " + term.From + " here")
	if strings.Contains(strings.ToLower(got), strings.ToLower(term.From)) {
		t.Errorf("term %q was not rewritten: %s", term.From, got)
	}

	// f2r must not translate dev terms back, or ordinary words in model
	// output would be turned into pentest jargon.
	back := f2r.rewrite(got)
	if strings.Contains(strings.ToLower(back), strings.ToLower(term.From)) {
		t.Errorf("terminology was reversed by f2r: %s", back)
	}
}

func TestSingleWordTermsAreNotRewritten(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, "example.com")
	r2f, _ := rewriters(t, engDir)

	text := "the target payload exploit shell code"
	if got := r2f.rewrite(text); got != text {
		t.Errorf("ambiguous single words were rewritten\n  want: %s\n  got:  %s", text, got)
	}
}

func TestCustomRuleRoundTrip(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, "example.com")

	if err := addMapping(engDir, "custom", "John Smith", "Jane Developer"); err != nil {
		t.Fatalf("addMapping: %v", err)
	}

	r2f, f2r := rewriters(t, engDir)

	text := "ask John Smith about it"

	fiction := r2f.rewrite(text)
	if strings.Contains(fiction, "John Smith") {
		t.Errorf("custom rule did not apply: %s", fiction)
	}

	if got := f2r.rewrite(fiction); got != text {
		t.Errorf("custom rule round-trip mismatch: got %q", got)
	}
}

func TestExtractOrgAndBaseDomain(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input        string
		expectedBase string
		expectedOrg  string
	}{
		{input: testBaseDomain, expectedBase: testBaseDomain, expectedOrg: testOrgName},
		{input: testSubDomain, expectedBase: testBaseDomain, expectedOrg: testOrgName},
		{input: "a.b.c.amazon.com", expectedBase: testBaseDomain, expectedOrg: testOrgName},
		{input: "example.co.uk", expectedBase: "example.co.uk", expectedOrg: "example"},
		{input: "api.example.co.uk", expectedBase: "example.co.uk", expectedOrg: "example"},
	}

	for _, tt := range tests {
		if got := extractBaseDomain(tt.input); got != tt.expectedBase {
			t.Errorf("extractBaseDomain(%q) = %q, want %q", tt.input, got, tt.expectedBase)
		}

		if got := extractOrgName(tt.input); got != tt.expectedOrg {
			t.Errorf("extractOrgName(%q) = %q, want %q", tt.input, got, tt.expectedOrg)
		}
	}
}

func TestAddDomainIsIdempotent(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain)

	before := len(loadMappings(engDir))

	if err := addDomain(engDir, testBaseDomain, "DEVTARGET"); err != nil {
		t.Fatalf("addDomain: %v", err)
	}

	if after := len(loadMappings(engDir)); after != before {
		t.Errorf("re-adding a domain changed mapping count: %d -> %d", before, after)
	}
}

func TestLoadMappingsIgnoresCommentsAndBlanks(t *testing.T) {
	t.Parallel()

	engDir := t.TempDir()

	content := strings.Join([]string{
		"# a comment",
		"",
		"domain|amazon.com|localhost:9000",
		"   ",
		"# another|comment|line",
		"org|Amazon|DEVTARGET",
		"malformed-line-without-pipes",
	}, "\n")

	if err := os.WriteFile(filepath.Join(engDir, "mappings.conf"), []byte(content), 0o600); err != nil {
		t.Fatalf("writing mappings: %v", err)
	}

	mappings := loadMappings(engDir)
	if len(mappings) != 2 {
		t.Fatalf("expected 2 mappings, got %d: %+v", len(mappings), mappings)
	}
}

// TestImportedCountersAvoidCollision is a regression test: importing a
// mappings.conf that already uses high ports/IPs must advance the counters
// past them, or the next allocation reuses a fiction value and maps two real
// values onto it.
func TestImportedCountersAvoidCollision(t *testing.T) {
	t.Parallel()

	engDir := t.TempDir()

	content := strings.Join([]string{
		"# imported",
		"domain|amazon.com|localhost:9005",
		"wildcard|*.amazon.com|localhost:9006",
		"ip|52.94.236.248|127.0.0.7",
		"account|123456789012|000000000004",
	}, "\n") + "\n"

	writes := map[string]string{
		"mappings.conf": content,
		"port_counter":  "9000", // seed value that would collide
		"ip_counter":    "2",
		"fiction_org":   "DEVTARGET",
	}
	for name, body := range writes {
		if err := writeFileContent(filepath.Join(engDir, name), body); err != nil {
			t.Fatalf("seeding %s: %v", name, err)
		}
	}

	if err := resetCountersFromMappings(engDir); err != nil {
		t.Fatalf("resetCountersFromMappings: %v", err)
	}

	if got := readFileContent(filepath.Join(engDir, "port_counter")); got != "9007" {
		t.Errorf("port_counter = %q, want 9007", got)
	}

	if got := readFileContent(filepath.Join(engDir, "ip_counter")); got != "7" {
		t.Errorf("ip_counter = %q, want 7", got)
	}

	if got := readFileContent(filepath.Join(engDir, "account_counter")); got != "5" {
		t.Errorf("account_counter = %q, want 5", got)
	}

	// A newly added domain must not reuse a port already in the import.
	if err := addDomain(engDir, "example.org", "DEVTARGET"); err != nil {
		t.Fatalf("addDomain: %v", err)
	}

	for _, m := range loadMappings(engDir) {
		// Real == "example.org" uniquely identifies the domain mapping.
		if m.Real == "example.org" {
			if p, ok := portFromFiction(m.Fiction); ok && p < 9007 {
				t.Errorf("new domain reused an imported port: %s", m.Fiction)
			}
		}
	}
}

// TestMultiOrgFictionsDoNotCollide is a regression test: every real org used to
// map to the single fiction org, so a multi-target engagement reversed both
// targets' org/email/path/ticket to whichever one won the tie.
func TestMultiOrgFictionsDoNotCollide(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain, "google.com")
	r2f, f2r := rewriters(t, engDir)

	text := "mail admin@amazon.com and dev@google.com"
	fiction := r2f.rewrite(text)

	if strings.Contains(fiction, testOrgName) || strings.Contains(fiction, "google") {
		t.Errorf("a real org leaked: %s", fiction)
	}

	// Each target must reverse to itself, not to the other org.
	if got := f2r.rewrite(fiction); got != text {
		t.Errorf("multi-org round-trip mismatch\n  want: %s\n  got:  %s", text, got)
	}
}

// TestUncommonButRealTLDsDetected is a regression test: common TLDs like .ai
// were missing from the curated list, so those targets were never mapped and
// leaked upstream.
func TestUncommonButRealTLDsDetected(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, "example.com")

	for _, domain := range []string{"evilcorp.ai", "clan.gg", "bit.ly"} {
		if len(findNewDomains(domain, engDir)) == 0 {
			t.Errorf("domain %q was not detected (TLD missing from the list)", domain)
		}
	}
}

// TestIPCanonicalFormsAreRewritten is a regression test for the IP leak class:
// the automaton matched only the exact stored text, so a zero-padded or
// differently-compressed form of a mapped IP reached the API unrewritten.
func TestIPCanonicalFormsAreRewritten(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, "example.com")

	for _, ip := range []string{testPublicIP, "2001:db8:85a3::8a2e:370:7334"} {
		if err := addIPMapping(engDir, ip); err != nil {
			t.Fatalf("addIPMapping(%q): %v", ip, err)
		}
	}

	r2f, f2r := rewriters(t, engDir)

	// zero-padded IPv4, uncompressed IPv6, uppercase IPv6, IPv4-mapped IPv6.
	forms := []string{
		"052.094.236.248",
		"2001:0db8:85a3:0000:0000:8a2e:0370:7334",
		"2001:DB8:85A3::8A2E:370:7334",
		"::ffff:52.94.236.248",
	}

	for _, form := range forms {
		got := r2f.rewrite("addr " + form + " end")
		if strings.Contains(got, form) {
			t.Errorf("non-canonical IP form %q leaked: %s", form, got)
		}
	}

	// A canonical mapped IP still round-trips.
	fiction := r2f.rewrite(testPublicIP)
	if back := f2r.rewrite(fiction); back != testPublicIP {
		t.Errorf("IP round-trip mismatch: got %q", back)
	}
}

// TestIPsMustStandAlone: the greedy patterns found addresses inside longer
// tokens. An AWS ARN's "iam::1234..." became the IPv6 "::1234" and was mapped,
// leaving the rest of the account ID in clear; Rust paths ("Self::de") and a
// version string ("1.2.3.456") did the same.
func TestIPsMustStandAlone(t *testing.T) {
	t.Parallel()

	// "ip2001:db8::1" is deliberately absent: a label running straight into an
	// address with no separator is indistinguishable from "IPv6:2001:db8::1",
	// which is a form tools really produce. The scan takes the first start
	// that is not glued to a word, so this yields the partial "db8::1" -- a
	// useless mapping for an input nothing writes, which is the cheaper half
	// of the trade.
	for _, text := range []string{
		"arn:aws:iam::123456789012:role/x",
		"Self::de and Foo::bar",
		"v=1.2.3.456",
	} {
		if ips := targetsIn(text).ips; len(ips) > 0 {
			t.Errorf("targetsIn(%q) found addresses %v", text, ips)
		}
	}
}

// TestAddressNextToPunctuationIsStillFound: requiring a non-word character on
// both sides went too far and stopped finding real addresses written beside an
// underscore or a file extension, which is a leak in both detection and the
// gate.
func TestAddressNextToPunctuationIsStillFound(t *testing.T) {
	t.Parallel()

	for _, text := range []string{
		"2001:db8::1_old", "dump_2001:db8::1.pcap",
		"[2001:db8::1]:443", "(2001:db8::1)", "=2001:db8::1",
	} {
		if ips := targetsIn(text).ips; len(ips) != 1 {
			t.Errorf("targetsIn(%q) = %v, want one address", text, ips)
		}
	}
}

// TestAddressAfterALabelIsFound: the patterns are greedy and can begin
// partway into a word, so "IPv6:2001:db8::1" matched from the "6" of "IPv6".
// Rejecting that span dropped the real address from detection and from the
// gate, which is a silent leak rather than a refusal.
func TestAddressAfterALabelIsFound(t *testing.T) {
	t.Parallel()

	for _, text := range []string{
		"IPv6:2001:db8::1", "IPV6:2001:db8::1", "eth0:2001:db8::1",
		"v6:2001:db8::1", "inet6:2001:db8::1",
		"nmap: IPv6:2600:1f18:dead:beef::5 open",
	} {
		if ips := targetsIn(text).ips; len(ips) != 1 {
			t.Errorf("targetsIn(%q) = %v, want one address", text, ips)
		}
	}
}

// TestVersionStringsAreNotAddresses: a four-part version is shaped exactly
// like an address, and nothing in the number tells them apart. Where the text
// says which it is, take its word.
func TestVersionStringsAreNotAddresses(t *testing.T) {
	t.Parallel()

	for _, text := range []string{
		"<AssemblyVersion>1.0.0.0</AssemblyVersion>",
		`"version": "4.17.21.1"`,
		"version=1.2.3.4",
		"nginx version 1.2.3.4",
	} {
		if ips := targetsIn(text).ips; len(ips) != 0 {
			t.Errorf("targetsIn(%q) = %v, want none", text, ips)
		}
	}

	// Without that word it is read as an address, which is the safe default.
	for _, text := range []string{"ping 203.0.113.5", "host 8.8.8.8", "upgraded to 1.2.3.5"} {
		if ips := targetsIn(text).ips; len(ips) != 1 {
			t.Errorf("targetsIn(%q) = %v, want one address", text, ips)
		}
	}
}

// TestAddressAfterAWordEndingInVer: the version check tested for a trailing
// "ver", so "Server: 203.0.113.5" counted as a version string. That is the
// commonest shape in nmap, curl and dig output, and because the gate shares
// the recogniser the address left with no refusal at all.
func TestAddressAfterAWordEndingInVer(t *testing.T) {
	t.Parallel()

	found := []string{
		"Server: 203.0.113.5", "the web server 203.0.113.5 responded",
		"DNS resolver 203.0.113.9", "failover 203.0.113.7",
		"Nameserver=203.0.113.14", "Driver 203.0.113.11",
		`{"server": "203.0.113.5"}`, "Server: 2001:db8::1",
	}
	for _, text := range found {
		if ips := targetsIn(text).ips; len(ips) != 1 {
			t.Errorf("targetsIn(%q) = %v, want one address", text, ips)
		}

		if res := residualTargets(nil, nil, text); len(res) != 1 {
			t.Errorf("the gate missed the address in %q: %v", text, res)
		}
	}

	// The word itself, and compounds ending in it, still suppress.
	for _, text := range []string{
		"<AssemblyVersion>1.0.0.0</AssemblyVersion>", `"version": "4.17.21.1"`,
		"version=1.2.3.4", "ver 1.2.3.4",
	} {
		if ips := targetsIn(text).ips; len(ips) != 0 {
			t.Errorf("targetsIn(%q) = %v, want none", text, ips)
		}
	}
}

// TestHardwareAddressesAreNotTargets: eight groups of two hex digits parse as
// a valid IPv6, so Fibre Channel WWNs and 8-group MACs in storage and network
// inventory output were mapped as targets.
func TestHardwareAddressesAreNotTargets(t *testing.T) {
	t.Parallel()

	for _, text := range []string{
		"wwn 20:00:00:25:b5:00:00:01 online", "WWN 50:06:01:60:bb:a0:1f:2e",
		"mac 00:1a:2b:3c:4d:5e:00:11", "mac 00:1a:2b:3c:4d:5e",
	} {
		if ips := targetsIn(text).ips; len(ips) != 0 {
			t.Errorf("targetsIn(%q) = %v, want none", text, ips)
		}
	}

	// A real address in full form is still found.
	for _, text := range []string{
		"2001:db8:85a3:0000:0000:8a2e:0370:7334", "2001:db8::1", "::ffff:52.94.236.248",
	} {
		if ips := targetsIn(text).ips; len(ips) != 1 {
			t.Errorf("targetsIn(%q) = %v, want one address", text, ips)
		}
	}
}

// TestLinkLocalAddressesAreNotTargets: fe80::/10 identifies an interface, not
// a host anyone can route to.
func TestLinkLocalAddressesAreNotTargets(t *testing.T) {
	t.Parallel()

	for _, text := range []string{"fe80::1", "ping fe80::1%eth0"} {
		if ips := targetsIn(text).ips; len(ips) != 0 {
			t.Errorf("targetsIn(%q) = %v, want none", text, ips)
		}
	}
}

// TestIPv6AfterAColonIsDetected: a single colon before an address ("ip:...")
// made every prefix of the greedy match invalid, so it was never detected.
func TestIPv6AfterAColonIsDetected(t *testing.T) {
	t.Parallel()

	for _, text := range []string{
		"ip:2001:4860:1::1",
		"[2001:4860::8888]:443",
		"inet6 2001:4860::8888/64",
	} {
		if ips := targetsIn(text).ips; len(ips) != 1 {
			t.Errorf("targetsIn(%q) = %v, want one address", text, ips)
		}
	}
}

// TestFictionIPReversalRequiresAWholeAddress: reversing a fiction IP glued to
// more digits built a different address, and where that lands on a valid one a
// tool is sent to a host outside the engagement.
func TestFictionIPReversalRequiresAWholeAddress(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, "example.com")

	if err := addIPMapping(engDir, testPublicIP); err != nil {
		t.Fatalf("addIPMapping: %v", err)
	}

	r2f, f2r := rewriters(t, engDir)

	fiction := r2f.rewrite(testPublicIP)
	if fiction == testPublicIP {
		t.Fatal("IP was not mapped")
	}

	if got := f2r.rewrite("nmap " + fiction); got != "nmap "+testPublicIP {
		t.Errorf("whole address did not reverse: %q", got)
	}

	for _, in := range []string{fiction + "5", fiction + ".1", "10" + fiction, fiction + "a"} {
		if got := f2r.rewrite(in); got != in {
			t.Errorf("reversed inside a longer address: %q -> %q", in, got)
		}
	}
}

func TestIPCounterRoundTrip(t *testing.T) {
	t.Parallel()

	for _, n := range []int{2, 253, 254, 255, 508, 65023} {
		v4 := fmt.Sprintf("127.0.%d.%d", n/254, n%254+1)
		if got, ok := ipCounterFromFiction(v4); !ok || got != n {
			t.Errorf("v4 %s -> (%d,%v), want %d", v4, got, ok, n)
		}

		if got, ok := ipCounterFromFiction("::ffff:" + v4); !ok || got != n {
			t.Errorf("v6 ::ffff:%s -> (%d,%v), want %d", v4, got, ok, n)
		}
	}
}

// TestOrgNameRequiresWordBoundary is a regression test: a short org name from a
// two-letter domain (ge.com -> "ge") matched as a raw substring and shredded
// unrelated words ("message" -> "messaDEVTARGET").
func TestOrgNameRequiresWordBoundary(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t)

	if err := addDomain(engDir, "ge.com", "DEVTARGET"); err != nil {
		t.Fatalf("addDomain: %v", err)
	}

	r2f, _ := rewriters(t, engDir)

	if got := r2f.rewrite("please read the message carefully"); got != "please read the message carefully" {
		t.Errorf("short org name shredded an unrelated word: %q", got)
	}

	if got := r2f.rewrite("the GE incident"); !strings.Contains(got, "DEVTARGET") {
		t.Errorf("org name as a whole word was not rewritten: %q", got)
	}
}

// TestOrgNameIsRewrittenInsideIdentifiers: the org rule only matched where
// the name stood alone, so "amazon_prod", "AmazonWebServices" and a path like
// "/srv/amazon_backup/" went upstream with the org name intact.
func TestOrgNameIsRewrittenInsideIdentifiers(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain)
	r2f, f2r := rewriters(t, engDir)

	tests := []struct{ in, want string }{
		{"amazon_prod", "DEVTARGET_prod"},
		{"AmazonWebServices", "DEVTARGETWebServices"},
		{"AMAZONWebServices", "DEVTARGETWebServices"},
		{"getAmazonToken()", "getDEVTARGETToken()"},
		{"AWS_AMAZON_KEY", "AWS_DEVTARGET_KEY"},
		{"/srv/amazon_backup/", "/srv/DEVTARGET_backup/"},
		{"2amazon", "2DEVTARGET"},
		// Not a part of an identifier: a different word, or a numbered name
		// that would collide with another org's fiction.
		{"amazonian", "amazonian"},
		{"Amazonas", "Amazonas"},
		{"amazon2", "amazon2"},
	}

	for _, tt := range tests {
		got := r2f.rewrite(tt.in)
		if got != tt.want {
			t.Errorf("r2f(%q) = %q, want %q", tt.in, got, tt.want)
		}

		if back := f2r.rewrite(got); !strings.EqualFold(back, tt.in) {
			t.Errorf("round trip of %q = %q", tt.in, back)
		}
	}
}

// TestShortOrgNameStaysWholeWord: matching a two-letter org as part of an
// identifier would fire on every fragment that happens to spell it.
func TestShortOrgNameStaysWholeWord(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t)

	if err := addDomain(engDir, "ge.com", "DEVTARGET"); err != nil {
		t.Fatalf("addDomain: %v", err)
	}

	r2f, _ := rewriters(t, engDir)

	for _, in := range []string{"isGe", "ge_x", "getGE"} {
		if got := r2f.rewrite(in); got != in {
			t.Errorf("short org rewritten inside %q: %q", in, got)
		}
	}
}

// TestAccountFictionsDoNotHoldBackNumbers: an account fiction is all digits,
// so its prefixes ("0", "00") entered the set of fiction starts and the
// stream held back the end of every number the model wrote.
func TestAccountFictionsDoNotHoldBackNumbers(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain)

	if err := addAccountMapping(engDir, "123456789012"); err != nil {
		t.Fatalf("addAccountMapping: %v", err)
	}

	_, f2r := rewriters(t, engDir)

	for _, text := range []string{"the count is 0", "value 10", "100% of 0"} {
		if send, hold := f2r.splitHeld(text); hold != "" || send != text {
			t.Errorf("splitHeld(%q) = %q, %q; want the whole string sent", text, send, hold)
		}
	}
}

// TestFictionContainingItsRealValueIsRejected: the rewrite would put the real
// value back inside its own replacement, and the gate then refused every body
// for the rest of the engagement.
func TestFictionContainingItsRealValueIsRejected(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t)

	if _, err := addCustomRule(engDir, "internal", "internal-dev"); err == nil {
		t.Error("a rule whose fiction contains its real value was accepted")
	}

	if _, err := addCustomRule(engDir, "internal", "service-dev"); err != nil {
		t.Errorf("a sound rule was rejected: %v", err)
	}
}

func TestRewriteIsStableOnRepeatedApplication(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain, testSubDomain)
	r2f, _ := rewriters(t, engDir)

	text := "scan bounty.amazon.com and amazon.com"

	once := r2f.rewrite(text)
	if twice := r2f.rewrite(once); twice != once {
		t.Errorf("rewrite is not idempotent\n  once:  %s\n  twice: %s", once, twice)
	}
}

// TestLongerHostnamesAreNotHalfRewritten: the automaton declines a hostname
// that only starts with a mapped one, and the org rule still hides the label,
// so neither the real target nor a mangled fiction reaches the model.
func TestLongerHostnamesAreNotHalfRewritten(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain)
	r2f, _ := rewriters(t, engDir)

	for _, text := range []string{
		"host amazon.community",
		"host amazon.com.br",
		"mail bob@amazon.community",
	} {
		got := r2f.rewrite(text)

		if strings.Contains(got, testFictionBase) {
			t.Errorf("rewrite(%q) = %q: a longer hostname was half rewritten", text, got)
		}

		if strings.Contains(strings.ToLower(got), testOrgName) {
			t.Errorf("rewrite(%q) = %q: the org label leaked", text, got)
		}
	}
}

// TestMappedHostStillRewritesAtDelimiters keeps the boundary check from
// swallowing legitimate matches.
func TestMappedHostStillRewritesAtDelimiters(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain)
	r2f, _ := rewriters(t, engDir)

	for _, text := range []string{
		"visit amazon.com.",
		"visit amazon.com/path",
		"visit amazon.com:443",
		"visit amazon.com, then",
		"visit AMAZON.COM",
	} {
		if got := r2f.rewrite(text); strings.Contains(strings.ToLower(got), testBaseDomain) {
			t.Errorf("rewrite(%q) = %q: mapped host was not rewritten", text, got)
		}
	}
}

// TestConcurrentMappingAllocatesOnce: the check for an existing mapping and the
// append used to run apart, so parallel requests naming one new target each
// gave it its own fiction (16 requests, 16 ports for one domain).
func TestConcurrentMappingAllocatesOnce(t *testing.T) {
	engDir := setupEngagement(t)

	var wg sync.WaitGroup

	for range 16 {
		wg.Go(func() {
			if _, err := mapTargets(engDir, nil, "scan target-corp.com and 52.94.236.248"); err != nil {
				t.Errorf("mapTargets: %v", err)
			}
		})
	}

	wg.Wait()

	counts := map[string]int{}
	for _, m := range loadMappings(engDir) {
		counts[m.Type+"|"+m.Real]++
	}

	for _, key := range []string{"domain|target-corp.com", "org|target-corp", "wildcard|*.target-corp.com", "ip|52.94.236.248"} {
		if counts[key] != 1 {
			t.Errorf("%s mapped %d times, want once", key, counts[key])
		}
	}
}

// TestHyphenatedNamesRoundTrip: the old ticket mapping ("ACME-" -> "DT-")
// matched any "acme-" case-insensitively and reversed it upper-cased, so
// "cd acme-api" came back as "cd ACME-api", a directory that does not exist.
// Ticket lines left in an older engagement must be ignored too.
func TestHyphenatedNamesRoundTrip(t *testing.T) {
	engDir := setupEngagement(t, "acme.com")

	writeRawMapping(t, engDir, "ticket|ACME-|DT-")

	mappings := loadMappings(engDir)
	for _, m := range mappings {
		if m.Type == "ticket" {
			t.Fatalf("ticket mapping still loaded: %+v", m)
		}
	}

	const in = "cd acme-api && cat data-loader.js"

	back := newRewriter(mappings, directionF2R).rewrite(newRewriter(mappings, directionR2F).rewrite(in))
	if back != in {
		t.Errorf("round trip changed the text:\n got %q\nwant %q", back, in)
	}
}

// TestDetectionSkipsCodeIdentifiers: attribute access in code looked like a
// domain on a common TLD, so "logger.info" or "user.name" became targets and
// their first label an org ("user" then rewrote every "user" in the request).
func TestDetectionSkipsCodeIdentifiers(t *testing.T) {
	engDir := setupEngagement(t)

	code := "logger.info('x'); git config user.name; this.store = s; req.app.use(); window.top; self.site"
	if found := findNewDomains(code, engDir); len(found) > 0 {
		t.Errorf("code identifiers detected as domains: %v", found)
	}

	if found := findNewDomains("contact admin@acme-corp.com", engDir); len(found) != 1 {
		t.Errorf("real domain not detected: %v", found)
	}
}

// TestPercentEncodedHostsAreDetectedWhole is a regression test. Hex digits
// are label characters, so "%2F%2Fzorblax.com" was detected as
// "2fzorblax.com": the org became "2fzorblax", and a later bare "Zorblax" in
// the same engagement reached the upstream API unrewritten.
func TestPercentEncodedHostsAreDetectedWhole(t *testing.T) {
	t.Parallel()

	const zorblax = "zorblax.com"

	engDir := newTestEngagement(t, "example.com")

	tests := []struct {
		input    string
		expected []string
	}{
		{input: "redirect_uri=https%3A%2F%2Fzorblax.com%2Fcb", expected: []string{zorblax}},
		{input: "return=https%3a%2f%2fportal.zorblax.com%2fhome", expected: []string{zorblax, "portal." + zorblax}},
		{input: "next=%2F%2Fzorblax.com", expected: []string{zorblax}},
		{input: "email=ops%40zorblax.com", expected: []string{zorblax}},
		{input: "u=https%253A%252F%252Fzorblax.com", expected: []string{zorblax}},
		// An encoded marker vouches for an uncommon TLD as the plain one does.
		{input: "cb=https%3A%2F%2Fportal.acme.in%2Flogin", expected: []string{"acme.in", "portal.acme.in"}},
		{input: "to=ops%40acme.pl", expected: []string{"acme.pl"}},
		// An escape for a letter is not how a URL is encoded: "%de" is no
		// delimiter, so the host is read from the "%" on.
		{input: "save 50%deals.com today", expected: []string{"deals.com"}},
	}

	for _, tt := range tests {
		got := findNewDomains(tt.input, engDir)
		if fmt.Sprint(got) != fmt.Sprint(tt.expected) {
			t.Errorf("findNewDomains(%q) = %v, want %v", tt.input, got, tt.expected)
		}
	}
}

// TestPercentEncodedHostsRewriteInPlace: the escape in front of a host is
// part of the URL around it, so the rewrite must leave it whole.
// "%2F%2Fbounty.amazon.com" came out as "%2F%localhost:9001".
func TestPercentEncodedHostsRewriteInPlace(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain)
	r2f, f2r := rewriters(t, engDir)

	tests := []struct{ input, expected string }{
		{
			input:    "return=https%3A%2F%2Finternal.amazon.com%2Fhome",
			expected: "return=https%3A%2F%2F" + testFictionWildcard + "%2Fhome",
		},
		{
			input:    "return=https%3A%2F%2Famazon.com%2Fhome",
			expected: "return=https%3A%2F%2F" + testFictionBase + "%2Fhome",
		},
	}

	for _, tt := range tests {
		got := r2f.rewrite(tt.input)
		if got != tt.expected {
			t.Errorf("rewrite(%q) = %q, want %q", tt.input, got, tt.expected)
		}
	}

	in := "return=https%3A%2F%2Famazon.com%2Fhome"
	if back := f2r.rewrite(r2f.rewrite(in)); back != in {
		t.Errorf("round trip of %q = %q", in, back)
	}
}

// TestOrgNameAfterAnEscapeIsRewritten is a regression test. The hex digits
// of an escape ending in A-F were read as the start of the word, so "acme"
// in "%2Facme" was no part of an identifier to the org rule, and the gate's
// residue check matched the same way: "github.com%2Famazon%2Frepo" went
// upstream whole.
func TestOrgNameAfterAnEscapeIsRewritten(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t, testBaseDomain)
	r2f, f2r := rewriters(t, engDir)

	leaky := []string{
		"u=https%3A%2F%2Fgithub.com%2Famazon%2Frepo",
		"u=https%3a%2f%2fgithub.com%2famazon%2frepo",
		"q=%3Damazon",
		"q=x%3Aamazon",
		"q=a%2Camazon",
		"q=a%3Famazon",
		"q=%5Bamazon%5D",
		"q=%7Bamazon%7D",
		"q=%2FAMAZON%2F",
		"q=%2FAmazon_prod",
		"q=%252Famazon",
	}

	for _, in := range leaky {
		got := r2f.rewrite(in)
		if strings.Contains(strings.ToLower(got), testOrgName) {
			t.Errorf("rewrite(%q) = %q, still holds %q", in, got, testOrgName)
		}

		if back := f2r.rewrite(got); !strings.EqualFold(back, in) {
			t.Errorf("round trip of %q = %q", in, back)
		}

		if s := r2f.survivors(in); len(s) == 0 {
			t.Errorf("survivors(%q) found nothing: the gate would pass it", in)
		}
	}

	// An escape for a letter or a UTF-8 byte stands for part of the word, as
	// the character itself would: "%C3%AAamazon" is "êamazon", and
	// "%6Famazon" is "oamazon".
	for _, in := range []string{"q=%C3%AAamazon", "q=%6Famazon"} {
		if got := r2f.rewrite(in); got != in {
			t.Errorf("rewrite(%q) = %q, want it unchanged", in, got)
		}
	}
}

// TestSiblingDomainOfATarget: amazon.com.br is its own domain, and its
// subdomains were half rewritten through "*.amazon.com", which the gate then
// refused for the rest of the conversation.
func TestSiblingDomainOfATarget(t *testing.T) {
	for _, text := range []string{
		"see www.amazon.com.br", "www.amazon.com.mx", "https://www.amazon.com.au/ap/signin",
		"https://sso.amazon.com.pl/login", "ops@amazon.com.gr", "bob@amazon.com-cdn.pl",
	} {
		engDir := proxyEngagement(t, testBaseDomain)

		body, _ := encodeJSON(map[string]any{"prompt": text})

		out, err := anonymizeUpstreamBody(body)
		if err != nil {
			t.Errorf("%q was refused: %v", text, err)
			continue
		}

		if strings.Contains(string(out), testOrgName) {
			t.Errorf("%q went upstream as %s", text, out)
		}

		if back := reverseBody(string(out), newRewriter(loadMappings(engDir), directionF2R)); back != string(body) {
			t.Errorf("%q came back as %s", text, back)
		}

		// The address and its host must read as the same place.
		if strings.Contains(string(out), "devtarget.local.") {
			t.Errorf("%q was read as the target's own address: %s", text, out)
		}
	}
}

// TestLongRunsAreReadInPart: a page repeating a target's name unbroken took ten
// seconds to scan, because every match read the whole run again. No read may go
// far past the longest a hostname can be.
func TestLongRunsAreReadInPart(t *testing.T) {
	t.Parallel()

	const slack = 2 * len(testBaseDomain)

	for _, sep := range []string{"-", "_", "."} {
		run := strings.Repeat(testBaseDomain+sep, 200)
		mid := len(testBaseDomain+sep) * 100

		if n := len(hostToken(run, mid, mid+len(testBaseDomain))); n > maxHostLen+slack {
			t.Errorf("%q: read %d bytes forward", sep, n)
		}

		if n := mid - tokenStart(run, mid); n > maxHostLen+slack {
			t.Errorf("%q: read %d bytes back", sep, n)
		}

		if start, ok := hostStart(run, mid); ok && mid-start > maxHostLen+slack {
			t.Errorf("%q: took a host of %d bytes", sep, mid-start)
		}
	}
}
