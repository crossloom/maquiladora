//go:build mage

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/crossloom/maquiladora/pkg/maquiladora"
)

var Default = Test

// what the servers are built on
const alpine = "alpine:3.25"

// tests with the servers in bin/; those that are not there are skipped
func Test() error { return run("go", "test", "./...") }

// downloads the released servers into bin/
func Servers() error {
	for _, name := range []string{"nginx", "haproxy", "caddy", "httpd"} {
		if err := fetch(name); err != nil {
			return err
		}
	}
	return nil
}

// builds nginx, haproxy and httpd into dist/ and bin/, on alpine or with docker
// or podman, and downloads caddy
func Build() error {
	args := append([]string{"build/build.sh"}, built...)
	if _, err := os.Stat("/etc/alpine-release"); err != nil {
		tool := "docker"
		if _, err := exec.LookPath(tool); err != nil {
			tool = "podman"
		}
		here, err := os.Getwd()
		if err != nil {
			return err
		}
		args = append([]string{tool, "run", "--rm", "-v", here + ":/repo", "-w", "/repo", alpine, "sh", "-ec",
			`apk add --no-cache build-base linux-headers perl pkgconf >/dev/null; exec "$@"`, "sh"}, args...)
	}
	if err := run(args[0], args[1:]...); err != nil {
		return err
	}
	return Unpack()
}

// puts the servers in dist/ into bin/, and downloads caddy
func Unpack() error {
	if err := os.MkdirAll("bin", 0o755); err != nil {
		return err
	}
	vs, err := readVersions()
	if err != nil {
		return err
	}
	for _, name := range built {
		if err := run("tar", "xzf", vs.get(name).archive(runtime.GOARCH), "-C", "bin", name); err != nil {
			return err
		}
	}
	return fetch("caddy")
}

func fetch(name string) error {
	path, err := new(maquiladora.Runner).Fetch(context.Background(), name)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	to := filepath.Join("bin", name)
	if err := errors.Join(os.MkdirAll("bin", 0o755), os.RemoveAll(to)); err != nil {
		return err
	}
	fmt.Println(to, maquiladora.Version(name))
	return os.WriteFile(to, b, 0o755)
}

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}
