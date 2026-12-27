package tanuki

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// scopeDomain is the fixture target for the scope tests; it is deliberately
// not testBaseDomain, so a scope entry and the shared fixtures cannot be
// confused for one another.
const scopeDomain = "acme.com"

func TestScopeCovers(t *testing.T) {
	t.Parallel()

	sc := parseScope("# a comment\n*.acme.com\n\nsub.other.net\n")

	if !slices.Equal(sc, scope{scopeDomain, "sub.other.net"}) {
		t.Fatalf("parseScope = %v", sc)
	}

	covered := []string{scopeDomain, "www.acme.com", "a.b.acme.com", "sub.other.net", "deep.sub.other.net"}
	for _, d := range covered {
		if !sc.covers(d) {
			t.Errorf("%s is not covered", d)
		}
	}

	for _, d := range []string{"other.net", "notacme.com", "acme.com.evil.io"} {
		if sc.covers(d) {
			t.Errorf("%s is covered", d)
		}
	}
}

// TestEmptyScopeTreatsEverythingAsTarget keeps an engagement that never set a
// scope behaving as it always has.
func TestEmptyScopeTreatsEverythingAsTarget(t *testing.T) {
	t.Parallel()

	if !(scope{}).isTarget("anything.com") {
		t.Error("an empty scope rejected a domain")
	}
}

// TestOutOfScopeDomainGetsNoOrgRule is what scope is for: one docs.pyframework.org
// in tool output used to create an org rule for "python" and rewrite the word
// everywhere, so "written in Python" reached the model as "written in
// DEVTARGET2".
func TestOutOfScopeDomainGetsNoOrgRule(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t)

	if _, err := addToScope(engDir, "*.acme.com"); err != nil {
		t.Fatalf("addToScope: %v", err)
	}

	if _, err := mapTargets(engDir, nil, "check bounty.acme.com and docs.pyframework.org"); err != nil {
		t.Fatalf("mapping: %v", err)
	}

	for _, m := range loadMappings(engDir) {
		if m.Type != mapDomain && m.Type != mapWildcard && strings.Contains(m.Real, "pyframework") {
			t.Errorf("out-of-scope domain got a derived mapping: %+v", m)
		}
	}

	r2f, f2r := rewriters(t, engDir)

	const text = "written in Pyframework, see docs.pyframework.org, scan bounty.acme.com"

	got := r2f.rewrite(text)
	if !strings.Contains(got, "written in Pyframework,") {
		t.Errorf("the word Pyframework was rewritten: %q", got)
	}

	for _, host := range []string{"docs.pyframework.org", "bounty.acme.com"} {
		if strings.Contains(got, host) {
			t.Errorf("%s was not hidden: %q", host, got)
		}
	}

	if back := f2r.rewrite(got); back != text {
		t.Errorf("round trip changed the text:\n got %q\nwant %q", back, text)
	}
}

// TestInScopeDomainKeepsDerivedMappings: scope must not cost a real target its
// org, email, path and cloud fictions.
func TestInScopeDomainKeepsDerivedMappings(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t)

	if _, err := addToScope(engDir, scopeDomain); err != nil {
		t.Fatalf("addToScope: %v", err)
	}

	if _, err := mapTargets(engDir, nil, "scan bounty.acme.com"); err != nil {
		t.Fatalf("mapping: %v", err)
	}

	for _, want := range []string{mapOrg, mapEmail, mapPath, mapCloud, mapWildcard} {
		if !slices.ContainsFunc(loadMappings(engDir), func(m mappingEntry) bool { return m.Type == want }) {
			t.Errorf("in-scope target has no %s mapping", want)
		}
	}
}

func TestScopeAddIsIdempotentAndRemovable(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t)

	added, err := addToScope(engDir, "ACME.com.")
	if err != nil || !added {
		t.Fatalf("addToScope = %v, %v", added, err)
	}

	if again, _ := addToScope(engDir, "*.acme.com"); again {
		t.Error("the same pattern was added twice")
	}

	removed, err := removeFromScope(engDir, scopeDomain)
	if err != nil || !removed {
		t.Fatalf("removeFromScope = %v, %v", removed, err)
	}

	if len(loadScope(engDir)) != 0 {
		t.Errorf("scope still holds %v", loadScope(engDir))
	}
}

// TestScopeRejectsMalformedPatterns: a stored typo can never match, and since
// any non-empty scope makes everything outside it host-only, a scope of
// nothing but typos quietly downgrades every target.
func TestScopeRejectsMalformedPatterns(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t)

	bad := []string{
		"", "*.", "acme.com\nevil.com", "a|b",
		"*.*.acme.com", "https://acme.com", "acme.com/", "**acme.com", "acme com",
	}
	for _, p := range bad {
		if _, err := addToScope(engDir, p); err == nil {
			t.Errorf("addToScope(%q) was accepted", p)
		}
	}

	if got := loadScope(engDir); len(got) != 0 {
		t.Errorf("a rejected pattern was stored: %v", got)
	}

	for _, p := range []string{scopeDomain, "*.sub.acme.co.uk"} {
		if _, err := addToScope(engDir, p); err != nil {
			t.Errorf("addToScope(%q) was rejected: %v", p, err)
		}
	}
}

// TestInScopeSubdomainOfAnOutOfScopeApex: the apex is mapped first and is not
// in scope, so it was mapped host-only; the subdomain then found the apex
// already mapped and skipped the derived set, leaving the org name, bucket and
// path to go upstream with nothing to refuse them.
func TestInScopeSubdomainOfAnOutOfScopeApex(t *testing.T) {
	engDir := proxyEngagement(t)

	if _, err := addToScope(engDir, "app.acme.com"); err != nil {
		t.Fatalf("addToScope: %v", err)
	}

	out, err := anonymizeUpstreamBody([]byte(`{"messages":[{"role":"user","content":` +
		`"test https://app.acme.com/ for Acme Corp; bucket s3://acme/dump; path /acme/etc"}]}`))
	if err != nil {
		t.Fatalf("anonymizeUpstreamBody: %v", err)
	}

	for _, realValue := range []string{"Acme", "s3://acme", "/acme/"} {
		if strings.Contains(string(out), realValue) {
			t.Errorf("%q reached the upstream body: %s", realValue, out)
		}
	}
}

// TestScopeAddPromotesAnAlreadyMappedDomain: detection never revisits a domain
// it has mapped, so one mapped before its scope entry stayed host-only.
func TestScopeAddPromotesAnAlreadyMappedDomain(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t)

	if _, err := addToScope(engDir, "other.example"); err != nil {
		t.Fatalf("addToScope: %v", err)
	}

	if _, err := mapTargets(engDir, nil, "acme corp owns acme.com"); err != nil {
		t.Fatalf("mapTargets: %v", err)
	}

	if slices.ContainsFunc(loadMappings(engDir), func(m mappingEntry) bool { return m.Type == mapOrg }) {
		t.Fatal("an out-of-scope domain got an org mapping")
	}

	if _, err := addToScope(engDir, scopeDomain); err != nil {
		t.Fatalf("addToScope: %v", err)
	}

	if !slices.ContainsFunc(loadMappings(engDir), func(m mappingEntry) bool { return m.Type == mapOrg }) {
		t.Error("scope add did not promote the already-mapped domain")
	}

	r2f, _ := rewriters(t, engDir)
	if got := r2f.rewrite("acme corp"); strings.Contains(got, "acme") {
		t.Errorf("org name still reaches upstream: %q", got)
	}
}

// TestContextDetectedDomainGetsNoOrgRule: recognising any real TLD by its
// surroundings made weak guesses into full targets. ".md", ".py", ".rs" and
// ".sh" are real TLDs, so dev output turned file references into orgs --
// "func main()" became "func DEVTARGET()" -- and one acme.com.community URL
// derived an org for "com", rewriting the word everywhere.
func TestContextDetectedDomainGetsNoOrgRule(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t)

	if _, err := mapTargets(engDir, nil,
		"src/main.rs:118 README.md:3 docs.rs/serde https://acme.com.community/ bounty.acme.com"); err != nil {
		t.Fatalf("mapTargets: %v", err)
	}

	for _, m := range loadMappings(engDir) {
		if m.Type == mapDomain || m.Type == mapWildcard {
			continue
		}

		// Only the common-TLD target earns a derived mapping.
		if !strings.Contains(m.Real, "acme") || strings.Contains(m.Real, "community") {
			t.Errorf("a weakly detected domain earned %s|%s|%s", m.Type, m.Real, m.Fiction)
		}
	}

	r2f, _ := rewriters(t, engDir)

	for _, code := range []string{
		"func main() {}", "git merge origin/main", "README section",
		"github.com", "the docs say", "dot com", "import test",
	} {
		if got := r2f.rewrite(code); got != code {
			t.Errorf("rewrite corrupted code: %q -> %q", code, got)
		}
	}
}

// TestScopeStillMapsAnUncommonTLDInFull: the common-TLD rule stands in for a
// scope, so once a scope exists the operator's word is what counts.
func TestScopeStillMapsAnUncommonTLDInFull(t *testing.T) {
	t.Parallel()

	engDir := newTestEngagement(t)

	if _, err := addToScope(engDir, "acme.in"); err != nil {
		t.Fatalf("addToScope: %v", err)
	}

	if _, err := mapTargets(engDir, nil, "visit https://portal.acme.in/login"); err != nil {
		t.Fatalf("mapTargets: %v", err)
	}

	if !slices.ContainsFunc(loadMappings(engDir), func(m mappingEntry) bool { return m.Type == mapOrg }) {
		t.Error("an in-scope target on an uncommon TLD got no org mapping")
	}
}

// TestScopeOverridesTheBuiltInIgnoreList: "scope add gitlab.com" was accepted,
// and sso.gitlab.com still went upstream with neither detection nor the gate
// saying a word.
func TestScopeOverridesTheBuiltInIgnoreList(t *testing.T) {
	engDir := proxyEngagement(t, testBaseDomain)

	if _, err := addToScope(engDir, "gitlab.com"); err != nil {
		t.Fatalf("addToScope: %v", err)
	}

	out, err := anonymizeUpstreamBody([]byte(`{"content":"scan sso.gitlab.com, code is on github.com"}`))
	if err != nil {
		t.Fatalf("anonymizeUpstreamBody: %v", err)
	}

	if strings.Contains(string(out), "gitlab") {
		t.Errorf("an in-scope domain went upstream: %s", out)
	}

	if !strings.Contains(string(out), "github.com") {
		t.Errorf("a domain outside the scope lost its default ignore: %s", out)
	}
}

func TestIgnorePrecedence(t *testing.T) {
	t.Setenv("TANUKI_IGNORE", "cdn.gitlab.com")

	sc := scope{"gitlab.com", "operator.org"}

	for domain, want := range map[string]bool{
		"sso.gitlab.com":     false, // scope beats the built-in list
		"cdn.gitlab.com":     true,  // the operator's own exclusion beats the scope
		"img.cdn.gitlab.com": true,
		"mail.operator.org":  false, // scope beats a per-request ignore
		"github.com":         true,
	} {
		if got := isIgnoredDomain(sc, domain, "operator.org"); got != want {
			t.Errorf("isIgnoredDomain(%s) = %v, want %v", domain, got, want)
		}
	}
}

// TestGateReportsAnInScopeIgnoredDomain covers the gate on its own: it has to
// see such a domain even if detection failed to map it.
func TestGateReportsAnInScopeIgnoredDomain(t *testing.T) {
	if got := residualTargets(scope{"gitlab.com"}, nil, "see sso.gitlab.com"); len(got) != 1 {
		t.Errorf("residualTargets = %v, want sso.gitlab.com", got)
	}
}

// TestIgnoredSiblingOfATargetIsNotALeak: the org rule for npmjs.com rewrites
// the name inside registry.npmjs.org, and the gate took the result for a leak.
func TestIgnoredSiblingOfATargetIsNotALeak(t *testing.T) {
	engDir := proxyEngagement(t, testBaseDomain)

	if _, err := addToScope(engDir, "npmjs.com"); err != nil {
		t.Fatalf("addToScope: %v", err)
	}

	for _, body := range []string{
		`{"content":"scan www.npmjs.com"}`,
		`{"content":"GET https://registry.npmjs.org/left-pad"}`,
		`{"content":"from NpmJs.org and Npmjs.org"}`,
	} {
		out, err := anonymizeUpstreamBody([]byte(body))
		if err != nil {
			t.Fatalf("%s was refused: %v", body, err)
		}

		if strings.Contains(string(out), "npmjs") {
			t.Errorf("the target's name went upstream: %s", out)
		}
	}
}

// TestGateStillCatchesAnUnknownHostUnderAFictionOrg keeps the exemption above
// narrow: a host that is not ignored is a leak, whatever its org label says.
func TestGateStillCatchesAnUnknownHostUnderAFictionOrg(t *testing.T) {
	engDir := proxyEngagement(t, testBaseDomain)
	rw := newRewriter(loadMappings(engDir), directionR2F)

	if err := checkResidual(rw, nil, nil, nil, "see hidden.devtarget.io"); err == nil {
		t.Error("the gate passed a host that is neither ignored nor tanuki's own")
	}
}

// TestScopedHostsAreFoundWhereverTheyAppear runs one target through the places
// detection does not trust, on the rewrite and the gate together: a miss leaks,
// and a disagreement refuses the conversation for good.
func TestScopedHostsAreFoundWhereverTheyAppear(t *testing.T) {
	for _, base := range []string{"acme.com", "acme.in", "gitlab.com", "docs.rs", "store.com"} {
		for _, format := range []string{
			"in scope: %s", "a reply from %s", "import %s", "Received: from %s by mx",
			"%s.html", "%s.md", "%s.zip", "%s.sh", "saved %s-access.log", "%s_backup.zip",
			"it was %s.We moved on", "it was %s.It works", "next%%2F%s", "https://%s-prod/",
			"x_%s", "ops@%s", "https://%s/login", "%s:8443",
		} {
			for _, prefix := range []string{"", "vpn.", "VPN.eu."} {
				engDir := proxyEngagement(t, testBaseDomain)

				if _, err := addToScope(engDir, base); err != nil {
					t.Fatalf("addToScope(%s): %v", base, err)
				}

				text := fmt.Sprintf(format, prefix+base)

				body, _ := encodeJSON(map[string]any{"prompt": text})

				out, err := anonymizeUpstreamBody(body)
				if err != nil {
					t.Errorf("%q was refused: %v", text, err)
					continue
				}

				got := strings.ToLower(string(out))
				if strings.Contains(got, base) || strings.Contains(got, "vpn") {
					t.Errorf("%q went upstream as %s", text, out)
				}

				rw := newRewriter(loadMappings(engDir), directionF2R)
				if back := reverseBody(string(out), rw); !strings.Contains(strings.ToLower(back), strings.ToLower(prefix)+base) {
					t.Errorf("%q came back as %s", text, back)
				}
			}
		}
	}
}

func TestScopeHostsInLeavesOtherNamesAlone(t *testing.T) {
	sc := scope{"acme.in"}

	for _, text := range []string{"https://acme.in.evil.com/", "notacme.in", "my-acme.in", "acme.info"} {
		if got := sc.hostsIn(text); len(got) != 0 {
			t.Errorf("hostsIn(%q) = %v, want none", text, got)
		}
	}
}

// TestSharedPlatformScopeMakesNoOrgOfAnOrdinaryWord: "myshopify.com" is a
// public suffix, so the name in front of it is a customer's.
func TestSharedPlatformScopeMakesNoOrgOfAnOrdinaryWord(t *testing.T) {
	engDir := proxyEngagement(t, testBaseDomain)

	if _, err := addToScope(engDir, "myshopify.com"); err != nil {
		t.Fatalf("addToScope: %v", err)
	}

	out, err := anonymizeUpstreamBody([]byte(`{"content":"the admin page is on admin.myshopify.com, not myshopify.com"}`))
	if err != nil {
		t.Fatalf("refused: %v", err)
	}

	if got := string(out); strings.Contains(got, "myshopify") || !strings.Contains(got, "the admin page") {
		t.Errorf("went upstream as %s", got)
	}
}

// TestAddressInScopeDoesNotBlockTheConversation: program scopes list addresses,
// and TANUKI_SCOPE accepts one.
func TestAddressInScopeDoesNotBlockTheConversation(t *testing.T) {
	engDir := proxyEngagement(t, testBaseDomain)

	for _, p := range []string{testPublicIP, "10.20.30.40", "10.20"} {
		if _, err := addToScope(engDir, p); err != nil {
			t.Fatalf("addToScope(%s): %v", p, err)
		}
	}

	out, err := anonymizeUpstreamBody([]byte(`{"content":"nmap 10.20.30.40 ` + testPublicIP + `"}`))
	if err != nil {
		t.Fatalf("refused: %v", err)
	}

	if strings.Contains(string(out), testPublicIP) {
		t.Errorf("a public address went upstream: %s", out)
	}
}
