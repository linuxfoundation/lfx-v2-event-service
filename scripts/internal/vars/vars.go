// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package vars reads the scripts' git-ignored credentials file.
package vars

import (
	"bufio"
	"net/url"
	"os"
	"strings"
)

// Read reads KEY=value lines. Values are never printed.
func Read(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	vars := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		k, v, found := strings.Cut(line, "=")
		if !found || strings.HasPrefix(line, "#") {
			continue
		}
		vars[strings.TrimSpace(strings.TrimPrefix(k, "export "))] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return vars, sc.Err()
}

// CventBase makes the host an https base ending in /ea.
func CventBase(host string) string {
	host = strings.TrimRight(host, "/")
	if !strings.HasPrefix(host, "http") {
		host = "https://" + host
	}
	if u, err := url.Parse(host); err == nil && !strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/ea") {
		host += "/ea"
	}
	return host
}
