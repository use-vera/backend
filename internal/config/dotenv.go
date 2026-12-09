package config

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"strings"
)

// loadDotEnv reads a local .env file into the environment, so `go run
// ./cmd/api` works the same as `make run` on a laptop.
//
// It only ever fills gaps: a variable already set in the real environment
// wins. And it never runs when the real environment says staging or
// production, so a stray .env can't change a deployed server's secrets.
func loadDotEnv(path string) error {
	return LoadDotEnv(path)
}

// LoadDotEnv is loadDotEnv for commands that don't load the full config,
// such as the migrator.
func LoadDotEnv(path string) error {
	switch Environment(os.Getenv("APP_ENV")) {
	case Staging, Production:
		return nil
	}
	file, err := os.Open(path) // #nosec G304 -- a fixed, local file name
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		key = strings.TrimSpace(key)
		if !found || key == "" {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		if _, set := os.LookupEnv(key); !set {
			if err := os.Setenv(key, value); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}
