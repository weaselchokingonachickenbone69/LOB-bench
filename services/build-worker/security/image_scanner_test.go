package security

import "testing"

func TestParseTrivyJSON(t *testing.T) {
	clean := `{"Results":[{"Target":"img","Vulnerabilities":[]}]}`
	if crit, high, err := parseTrivyJSON([]byte(clean)); err != nil || crit || high {
		t.Fatalf("clean report misclassified: crit=%v high=%v err=%v", crit, high, err)
	}

	// Ensure summary text mentioning CRITICAL outside Vulnerabilities does not trigger.
	summary := `{"Metadata":{"Note":"CRITICAL: 0"},"Results":[{"Target":"img","Vulnerabilities":null}]}`
	if crit, high, err := parseTrivyJSON([]byte(summary)); err != nil || crit || high {
		t.Fatalf("summary text misclassified: crit=%v high=%v err=%v", crit, high, err)
	}

	vuln := `{"Results":[{"Target":"img","Vulnerabilities":[{"Severity":"HIGH"},{"Severity":"CRITICAL"}]}]}`
	if crit, high, err := parseTrivyJSON([]byte(vuln)); err != nil || !crit || !high {
		t.Fatalf("expected crit=true high=true, got crit=%v high=%v err=%v", crit, high, err)
	}
}
