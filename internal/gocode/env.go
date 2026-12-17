// Package gocode is work on Go repositories. A solution is a patch, and a test is
// a Go test function in a file of its own.
package gocode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"balto/internal/box"
)

// ConfigFile is where a repository says what its tests need. Agents cannot change it.
const ConfigFile = ".balto.json"

// Config is the content of that file. All of it is optional.
type Config struct {
	Services []box.Service     `json:"services"`
	Env      map[string]string `json:"env"`
	Flags    []string          `json:"test_flags"`   // for go test, such as -race
	Minutes  int               `json:"test_minutes"` // how long all the existing tests may take; default 15
	Memory   string            `json:"memory"`       // default 8g
}

func readConfig(dir string) (c Config, err error) {
	b, err := os.ReadFile(filepath.Join(dir, ConfigFile))
	if err == nil {
		d := json.NewDecoder(bytes.NewReader(b))
		d.DisallowUnknownFields()
		if err = d.Decode(&c); err != nil {
			return c, fmt.Errorf("%s: %w", ConfigFile, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return c, err
	}
	if c.Minutes <= 0 {
		c.Minutes = 15
	}
	if c.Memory == "" {
		c.Memory = "8g"
	}
	return c, nil
}

var goVersion = regexp.MustCompile(`(?m)^(?:toolchain go|go )([0-9]+\.[0-9]+(?:\.[0-9]+)?)\s*$`)

// The image holds the modules, and the build cache as it was when the image was
// made, so that nothing needs the internet later and little is compiled twice.
const dockerfile = `FROM golang:%s
ENV GOTOOLCHAIN=local GOFLAGS=-mod=readonly GOCACHE=/cache GOMODCACHE=/mod
WORKDIR /warm
COPY go.mod go.su[m] ./
RUN go mod download
ENV GOPROXY=off
COPY . .
RUN go build ./... ; go vet ./... ; go test %s -run '^$' ./... ; true
RUN rm -rf /warm && chmod -R a+rwX /cache
WORKDIR /work
`

var building sync.Mutex

// Image returns the image for a repository's files, and builds it if its modules
// have changed since the last time. Building is the only step that uses the internet.
func Image(ctx context.Context, dir string) (string, Config, error) {
	c, err := readConfig(dir)
	if err != nil {
		return "", c, err
	}
	mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return "", c, errors.New("this repository has no go.mod at its top")
	}
	v := goVersion.FindAllSubmatch(mod, -1)
	if v == nil {
		return "", c, errors.New("go.mod does not say which version of Go it needs")
	}
	sum, _ := os.ReadFile(filepath.Join(dir, "go.sum"))
	recipe := fmt.Sprintf(dockerfile, v[len(v)-1][1], strings.Join(c.Flags, " "))
	h := sha256.New()
	for _, part := range [][]byte{mod, sum, []byte(recipe)} {
		fmt.Fprintf(h, "%d:", len(part))
		h.Write(part)
	}
	name := fmt.Sprintf("balto-go:%x", h.Sum(nil)[:10])

	building.Lock()
	defer building.Unlock()
	if exec.CommandContext(ctx, "docker", "image", "inspect", name).Run() == nil {
		return name, c, nil
	}
	cmd := exec.CommandContext(ctx, "docker", "build", "--quiet", "--tag", name, "--label", "balto.image=go", "--file", "-", dir)
	cmd.Stdin = strings.NewReader(recipe)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", c, fmt.Errorf("building the image for this repository: %s", tail(string(out), 1500))
	}
	return name, c, nil
}

// Box starts a container for a repository's files.
func Box(ctx context.Context, owner, dir string, writable bool) (*box.Container, Config, error) {
	image, c, err := Image(ctx, dir)
	if err != nil {
		return nil, c, err
	}
	b, err := box.Start(ctx, box.Spec{Owner: owner, Image: image, Dir: dir, Writable: writable, Env: c.Env, Services: c.Services,
		Volumes: []string{"/cache"}, Memory: c.Memory, CPUs: "6"})
	return b, c, err
}

func tail(s string, n int) string {
	if s = strings.TrimSpace(s); len(s) > n {
		s = "..." + s[len(s)-n:]
	}
	return s
}

func minutes(n int) time.Duration { return time.Duration(n) * time.Minute }
