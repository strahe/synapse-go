package upstream

import (
	"regexp"
	"testing"
)

var gitCommitRE = regexp.MustCompile(`^[a-f0-9]{40}$`)

func TestFilecoinServicesRefFormat(t *testing.T) {
	t.Parallel()

	if !gitCommitRE.MatchString(FilecoinServicesRef) {
		t.Fatalf("FilecoinServicesRef = %q, want 40-character lowercase hex commit", FilecoinServicesRef)
	}
}
