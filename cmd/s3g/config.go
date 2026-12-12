package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/client"
)

// config is resolved from defaults, then the config file, then the
// environment, then flags.
type config struct {
	URL     string
	Offline bool
	DB      string
	// File is the config file that was read, if any.
	File string
}

type env func(string) string

// xdgDir returns $<envVar>/s3g, or ~/<fallback>/s3g.
func xdgDir(getenv env, envVar, fallback string) string {
	if d := getenv(envVar); d != "" && filepath.IsAbs(d) {
		return filepath.Join(d, "s3g")
	}
	home := getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, fallback, "s3g")
}

func configPath(getenv env) string {
	if p := getenv("S3G_CONFIG"); p != "" {
		return p
	}
	return filepath.Join(xdgDir(getenv, "XDG_CONFIG_HOME", ".config"), "config")
}

func dataDir(getenv env) string  { return xdgDir(getenv, "XDG_DATA_HOME", ".local/share") }
func stateDir(getenv env) string { return xdgDir(getenv, "XDG_STATE_HOME", ".local/state") }

func parseBool(name, v string) (bool, error) {
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return false, fmt.Errorf("%s: %q is not true or false", name, v)
	}
	return b, nil
}

func loadConfig(getenv env) (config, error) {
	c := config{URL: client.DefaultURL, DB: filepath.Join(dataDir(getenv), "s3g.db")}
	path := configPath(getenv)
	f, err := os.Open(path)
	switch {
	case err == nil:
		defer f.Close()
		c.File = path
		sc := bufio.NewScanner(f)
		for n := 1; sc.Scan(); n++ {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				return c, fmt.Errorf("%s:%d: want key = value", path, n)
			}
			k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"`)
			switch k {
			case "url":
				c.URL = v
			case "db":
				c.DB = v
			case "offline":
				if c.Offline, err = parseBool(fmt.Sprintf("%s:%d", path, n), v); err != nil {
					return c, err
				}
			default:
				return c, fmt.Errorf("%s:%d: unknown key %q (want url, db or offline)", path, n, k)
			}
		}
		if err := sc.Err(); err != nil {
			return c, err
		}
	case !os.IsNotExist(err):
		return c, err
	}
	if v := getenv("S3G_URL"); v != "" {
		c.URL = v
	}
	if v := getenv("S3G_DB"); v != "" {
		c.DB = v
	}
	if v := getenv("S3G_OFFLINE"); v != "" {
		if c.Offline, err = parseBool("S3G_OFFLINE", v); err != nil {
			return c, err
		}
	}
	return c, nil
}
