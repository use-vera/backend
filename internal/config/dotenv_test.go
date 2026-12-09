package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDotEnvFillsGapsOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(path, []byte("# comment\nVERA_TEST_A=from-file\nexport VERA_TEST_B=\"quoted\"\nVERA_TEST_C=from-file\n"), 0o600)
	t.Setenv("VERA_TEST_C", "from-environment")
	t.Setenv("APP_ENV", "")
	os.Unsetenv("VERA_TEST_A")
	os.Unsetenv("VERA_TEST_B")
	t.Cleanup(func() { os.Unsetenv("VERA_TEST_A"); os.Unsetenv("VERA_TEST_B") })

	if err := loadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("VERA_TEST_A") != "from-file" || os.Getenv("VERA_TEST_B") != "quoted" || os.Getenv("VERA_TEST_C") != "from-environment" {
		t.Fatalf("got A=%q B=%q C=%q", os.Getenv("VERA_TEST_A"), os.Getenv("VERA_TEST_B"), os.Getenv("VERA_TEST_C"))
	}
}

func TestDotEnvIsIgnoredWhenDeployed(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(path, []byte("VERA_TEST_D=from-file\n"), 0o600)
	t.Setenv("APP_ENV", "production")
	os.Unsetenv("VERA_TEST_D")
	if err := loadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	if _, set := os.LookupEnv("VERA_TEST_D"); set {
		t.Fatal("a .env must not be read in production")
	}
}
