//go:build mage

package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// a fork releases to itself
var repo = cmp.Or(os.Getenv("GITHUB_REPOSITORY"), "crossloom/maquiladora")

const (
	versionsFile = "build/versions"
	pinsFile     = "pkg/maquiladora/servers.json"
)

// servers built here; caddy is released by its own project
var built = []string{"nginx", "haproxy", "httpd"}

var arches = []string{"amd64", "arm64"}

// a line of build/versions
type source struct{ name, version, url, sha256, libraries string }

func (s *source) archive(arch string) string {
	return fmt.Sprintf("dist/%s-%s-linux-%s.tar.gz", s.name, s.version, arch)
}

type versions struct {
	comments []string
	sources  []*source
}

func (v *versions) get(name string) *source {
	for _, s := range v.sources {
		if s.name == name {
			return s
		}
	}
	panic("no " + name + " in " + versionsFile)
}

func readVersions() (*versions, error) {
	b, err := os.ReadFile(versionsFile)
	if err != nil {
		return nil, err
	}
	v := &versions{}
	for line := range strings.Lines(string(b)) {
		if strings.HasPrefix(line, "#") {
			v.comments = append(v.comments, line)
			continue
		}
		f := append(strings.Fields(line), "")
		if len(f) < 5 {
			return nil, fmt.Errorf("%s: %q", versionsFile, line)
		}
		v.sources = append(v.sources, &source{f[0], f[1], f[2], f[3], f[4]})
	}
	return v, nil
}

func (v *versions) write() error {
	b := strings.Join(v.comments, "")
	for _, s := range v.sources {
		b += strings.TrimSpace(strings.Join([]string{s.name, s.version, s.url, s.sha256, s.libraries}, " ")) + "\n"
	}
	return os.WriteFile(versionsFile, []byte(b), 0o644)
}

// servers.json, see pkg/maquiladora/fetch.go
type pin struct {
	Version string          `json:"version"`
	Build   string          `json:"build,omitempty"` // what it was built from
	Files   map[string]file `json:"files"`
}

type file struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

func readPins() (pins map[string]*pin, err error) {
	b, err := os.ReadFile(pinsFile)
	if err != nil {
		return nil, err
	}
	return pins, json.Unmarshal(b, &pins)
}

func writePins(pins map[string]*pin) error {
	b, err := json.MarshalIndent(pins, "", "\t")
	if err != nil {
		return err
	}
	return os.WriteFile(pinsFile, append(b, '\n'), 0o644)
}

// changes with anything that changes the binary
func (v *versions) inputs(name string) (string, error) {
	h := sha256.New()
	files := []string{"build/build.sh"}
	if name == "httpd" {
		files = append(files, "build/httpd.modules")
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		h.Write(b)
	}
	s := v.get(name)
	for _, part := range append([]string{name}, strings.Split(s.libraries, ",")...) {
		fmt.Fprintln(h, *v.get(part))
	}
	fmt.Fprintln(h, alpine)
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// prints the servers whose release is older than what build/ makes
func Changed() error {
	names, err := changed()
	fmt.Println(strings.Join(names, " "))
	return err
}

func changed() (names []string, err error) {
	v, err := readVersions()
	if err != nil {
		return nil, err
	}
	pins, err := readPins()
	if err != nil {
		return nil, err
	}
	for _, name := range built {
		now, err := v.inputs(name)
		if err != nil {
			return nil, err
		}
		if pins[name].Build != now {
			names = append(names, name)
		}
	}
	return names, nil
}

// publishes the changed servers in dist/, both architectures, as releases of
// their own and writes them to servers.json. DRY=1 only does the latter
func Release() error {
	names, err := changed()
	if err != nil {
		return err
	}
	v, err := readVersions()
	if err != nil {
		return err
	}
	pins, err := readPins()
	if err != nil {
		return err
	}
	for _, name := range names {
		s := v.get(name)
		build, err := v.inputs(name)
		if err != nil {
			return err
		}
		tag, err := freeTag(name + "-" + s.version)
		if err != nil {
			return err
		}
		p := &pin{Version: s.version, Build: build, Files: map[string]file{}}
		var assets []string
		for _, arch := range arches {
			path := s.archive(arch)
			sum, err := sumFile(path)
			if err != nil {
				return err
			}
			assets = append(assets, path)
			p.Files[arch] = file{"https://github.com/" + repo + "/releases/download/" + tag + "/" + strings.TrimPrefix(path, "dist/"), sum}
		}

		notes := "# " + name + " " + s.version + "\n\n- static, linux amd64 and arm64\n"
		for _, lib := range strings.Split(s.libraries, ",") {
			notes += "- " + lib + " " + v.get(lib).version + "\n"
		}
		if name == "haproxy" {
			notes += "- sources, as the gpl asks for\n"
			for _, part := range append([]string{name}, strings.Split(s.libraries, ",")...) {
				url := v.get(part).url
				assets = append(assets, "dist/"+url[strings.LastIndexByte(url, '/')+1:])
			}
		}
		if os.Getenv("DRY") != "" {
			fmt.Printf("%s\n%s%s\n\n", tag, notes, strings.Join(assets, "\n"))
		} else if err := run("gh", append([]string{"release", "create", tag, "-R", repo, "--title", tag, "--notes", notes, "--latest=false"}, assets...)...); err != nil {
			return err
		}
		pins[name] = p
	}
	return writePins(pins)
}

// the same version built again gets a number
func freeTag(base string) (string, error) {
	var releases []struct{ Tag_name string }
	if err := gh("repos/"+repo+"/releases?per_page=100", &releases); err != nil {
		return "", err
	}
	tag := base
	for n := 2; slices.ContainsFunc(releases, func(r struct{ Tag_name string }) bool { return r.Tag_name == tag }); n++ {
		tag = base + "-" + strconv.Itoa(n)
	}
	return tag, nil
}

func sumFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), err
}

// where to look for the versions of a source. a branch is changed by hand here
type upstream struct {
	github string // repository with releases, or
	index  string // directory listing with a .sha256 next to every file
	match  string // the version is the group
}

var upstreams = map[string]upstream{
	"nginx":    {github: "nginx/nginx", match: `^release-(1\.30\.\d+)$`},
	"haproxy":  {index: "https://www.haproxy.org/download/3.4/src/", match: `"haproxy-(3\.4\.\d+)\.tar\.gz"`},
	"httpd":    {index: "https://archive.apache.org/dist/httpd/", match: `"httpd-(2\.4\.\d+)\.tar\.gz"`},
	"openssl":  {github: "openssl/openssl", match: `^openssl-(3\.5\.\d+)$`},
	"pcre2":    {github: "PCRE2Project/pcre2", match: `^pcre2-(10\.\d+)$`},
	"zlib":     {github: "madler/zlib", match: `^v(1\.\d+(?:\.\d+)*)$`},
	"expat":    {github: "libexpat/libexpat", match: `^R_(2_\d+_\d+)$`},
	"nghttp2":  {github: "nghttp2/nghttp2", match: `^v(1\.\d+\.\d+)$`},
	"apr":      {index: "https://archive.apache.org/dist/apr/", match: `"apr-(1\.7\.\d+)\.tar\.gz"`},
	"apr-util": {index: "https://archive.apache.org/dist/apr/", match: `"apr-util-(1\.6\.\d+)\.tar\.gz"`},
}

type ghRelease struct {
	Tag_name   string
	Prerelease bool
	Assets     []struct{ Name, Digest, Browser_download_url string }
}

// writes the newest versions of the servers and their libraries to
// build/versions, and of caddy to servers.json
func Update() error {
	v, err := readVersions()
	if err != nil {
		return err
	}
	for _, s := range v.sources {
		if err := s.update(); err != nil {
			return fmt.Errorf("%s: %w", s.name, err)
		}
	}
	if err := v.write(); err != nil {
		return err
	}
	return updateCaddy()
}

func (s *source) update() error {
	up, ok := upstreams[s.name]
	if !ok {
		return fmt.Errorf("no upstream")
	}
	match := regexp.MustCompile(up.match)
	newest, sum := s.version, ""
	if up.github != "" {
		var releases []ghRelease
		if err := gh("repos/"+up.github+"/releases?per_page=100", &releases); err != nil {
			return err
		}
		for _, r := range releases {
			m := match.FindStringSubmatch(r.Tag_name)
			if m == nil || r.Prerelease {
				continue
			}
			version := strings.ReplaceAll(m[1], "_", ".")
			if compare(version, newest) <= 0 {
				continue
			}
			for _, a := range r.Assets {
				if a.Name == s.name+"-"+version+".tar.gz" {
					newest, sum = version, strings.TrimPrefix(a.Digest, "sha256:")
				}
			}
		}
	} else {
		page, err := get(up.index)
		if err != nil {
			return err
		}
		for _, m := range match.FindAllStringSubmatch(string(page), -1) {
			if compare(m[1], newest) > 0 {
				newest = m[1]
			}
		}
	}
	if newest == s.version {
		return nil
	}
	url := strings.ReplaceAll(s.url, s.version, newest)
	url = strings.ReplaceAll(url, strings.ReplaceAll(s.version, ".", "_"), strings.ReplaceAll(newest, ".", "_"))
	if up.index != "" {
		b, err := get(url + ".sha256")
		if err != nil {
			return err
		}
		sum, _, _ = strings.Cut(string(b), " ")
	}
	b, err := get(url)
	if err != nil {
		return err
	}
	if got := sha256.Sum256(b); hex.EncodeToString(got[:]) != sum {
		return fmt.Errorf("%s does not have the published sha256 %q", url, sum)
	}
	fmt.Println(s.name, s.version, "->", newest)
	s.version, s.url, s.sha256 = newest, url, sum
	return nil
}

func updateCaddy() error {
	pins, err := readPins()
	if err != nil {
		return err
	}
	var r ghRelease
	if err := gh("repos/caddyserver/caddy/releases/latest", &r); err != nil {
		return err
	}
	version := strings.TrimPrefix(r.Tag_name, "v")
	if version == pins["caddy"].Version {
		return nil
	}
	p := &pin{Version: version, Files: map[string]file{}}
	for _, arch := range arches {
		for _, a := range r.Assets {
			if a.Name == "caddy_"+version+"_linux_"+arch+".tar.gz" {
				p.Files[arch] = file{a.Browser_download_url, strings.TrimPrefix(a.Digest, "sha256:")}
			}
		}
		if len(p.Files[arch].SHA256) != 64 {
			return fmt.Errorf("caddy %s: no build for %s", version, arch)
		}
	}
	fmt.Println("caddy", pins["caddy"].Version, "->", version)
	pins["caddy"] = p
	return writePins(pins)
}

func compare(a, b string) int {
	numbers := func(s string) (n []int) {
		for _, part := range strings.Split(s, ".") {
			i, _ := strconv.Atoi(part)
			n = append(n, i)
		}
		return n
	}
	return slices.Compare(numbers(a), numbers(b))
}

func get(url string) ([]byte, error) {
	res, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, res.Status)
	}
	return io.ReadAll(res.Body)
}

func gh(path string, into any) error {
	cmd := exec.Command("gh", "api", path)
	cmd.Stderr = os.Stderr
	b, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("gh api %s: %w", path, err)
	}
	return json.NewDecoder(bytes.NewReader(b)).Decode(into)
}
