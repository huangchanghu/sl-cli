package dotenv

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRead(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.env")
	b := filepath.Join(dir, "b.env")
	if err := os.WriteFile(a, []byte("X=1\nY='quoted value'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("X=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env, err := Read(a, filepath.Join(dir, "missing.env"), b)
	if err != nil {
		t.Fatal(err)
	}
	if env["X"] != "2" || env["Y"] != "quoted value" {
		t.Errorf("env = %v", env)
	}
	if _, ok := os.LookupEnv("Y"); ok {
		t.Error("Read must not modify process env")
	}
}
