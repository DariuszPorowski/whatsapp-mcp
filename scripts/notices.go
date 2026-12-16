//go:build ignore

// Collect notices for the Go runtime and the union of modules linked on the release targets.
package main

import (
	"bytes"
	"fmt"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: go run scripts/notices.go OUTPUT [GOOS/GOARCH ...]")
	}
	targets := os.Args[2:]
	if len(targets) == 0 {
		targets = []string{runtime.GOOS + "/" + runtime.GOARCH}
	}
	dirs := map[string]string{runtime.Version(): runtime.GOROOT()}
	for _, target := range targets {
		system, arch, ok := strings.Cut(target, "/")
		if !ok {
			log.Fatalf("invalid release target %q", target)
		}
		const format = `{{with .Module}}{{if not .Main}}{{.Path}}@{{.Version}}|{{.Dir}}{{end}}{{end}}`
		cmd := exec.Command("go", "list", "-mod=readonly", "-deps", "-f", format, "./cmd/whatsapp-mcp")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+system, "GOARCH="+arch)
		cmd.Stderr = os.Stderr
		list, err := cmd.Output()
		if err != nil {
			log.Fatalf("list dependencies for %s: %v", target, err)
		}
		for line := range strings.Lines(string(list)) {
			name, dir, ok := strings.Cut(strings.TrimSpace(line), "|")
			if name == "" {
				continue
			}
			if !ok || dir == "" {
				log.Fatalf("missing module directory for %q", name)
			}
			dirs[name] = dir
		}
	}

	var out bytes.Buffer
	out.Write(read("NOTICE"))
	for _, name := range slices.Sorted(maps.Keys(dirs)) {
		dir := dirs[name]
		files, err := os.ReadDir(dir)
		if err != nil {
			log.Fatal(err)
		}
		found := false
		for _, file := range files {
			base := strings.ToUpper(file.Name())
			if file.IsDir() || !(strings.HasPrefix(base, "LICENSE") || strings.HasPrefix(base, "NOTICE") || base == "COPYING") {
				continue
			}
			fmt.Fprintf(&out, "\n\n--- %s / %s ---\n\n", name, file.Name())
			out.Write(read(filepath.Join(dir, file.Name())))
			found = true
		}
		if !found {
			log.Fatalf("missing license or notice for %s", name)
		}
	}
	if err := os.MkdirAll(filepath.Dir(os.Args[1]), 0755); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(os.Args[1], out.Bytes(), 0644); err != nil {
		log.Fatal(err)
	}
}

func read(path string) []byte {
	data, err := os.ReadFile(path)
	if err != nil {
		log.Fatal(err)
	}
	return data
}
