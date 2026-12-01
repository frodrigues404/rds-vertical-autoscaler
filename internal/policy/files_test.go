package policy

import (
	"os"
	"path/filepath"
	"testing"
)

// TestPolicyFiles validates every policy document in the repository with the
// same parser the Lambdas use, so a bad file fails here and not in AWS.
func TestPolicyFiles(t *testing.T) {
	var files []string
	for _, pattern := range []string{
		"../../examples/policies/*.json",
		"../../examples/templates/*.json",
		"../../deploy/terraform/envs/*/policies/*.json",
	} {
		m, _ := filepath.Glob(pattern)
		files = append(files, m...)
	}
	if len(files) == 0 {
		t.Fatal("no policy files found")
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Parse(data); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}
