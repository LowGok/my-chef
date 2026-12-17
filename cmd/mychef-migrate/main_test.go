package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRestoreRejectsAmbiguousPilotStoreArguments(t *testing.T) {
	originalArgs := os.Args
	t.Cleanup(func() { os.Args = originalArgs })

	const apple = "--app-sandbox-billing-store=apple"
	for _, test := range []struct {
		name      string
		arguments []string
		reason    string
	}{
		{"positional", []string{"apple", apple}, "restore does not accept positional arguments"},
		{"end of flags", []string{"--", apple}, "restore does not accept positional arguments"},
		{"conflicting stores", []string{apple, "--app-sandbox-billing-store=play"}, "may be specified only once"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			destination := filepath.Join(root, "restore.db")
			os.Args = append([]string{
				"mychef-migrate", "restore", "--db", destination, "--file", filepath.Join(root, "backup.db"),
			}, test.arguments...)
			if err := run(); err == nil || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("restore returned %v, expected %q", err, test.reason)
			}
			if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
				t.Fatalf("ambiguous restore reached storage: %v, %v", files, err)
			}
		})
	}
}
