package testdb

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// runID is this test binary's own mark. Every database and container the
// binary creates carries it, so binaries that share a server never collide
// and a database left behind names the run that left it.
var runID = newRunID()

func newRunID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b) // never returns an error
	return hex.EncodeToString(b)
}

// maxBranchPart bounds the branch in a container's name.
const maxBranchPart = 40

var outsideNames = regexp.MustCompile(`[^a-z0-9_.-]+`)

// containerName names the container a run starts for a dialect after the
// repository and the branch checked out around dir, so a container on a busy
// machine can be traced to the work that started it. A detached HEAD leaves
// the branch out, and outside a repository "testdb" stands in for both.
func containerName(dir, dialect, run string) string {
	folder, branch := checkout(dir)
	folder = namePart(folder)
	if folder == "" {
		folder = "testdb"
	}
	if _, rest, ok := strings.Cut(branch, "/"); ok {
		branch = rest
	}
	branch = namePart(branch)
	branch = strings.TrimRight(branch[:min(len(branch), maxBranchPart)], "._-")

	name := folder
	if branch != "" {
		name += "-" + branch
	}
	return name + "-" + dialect + "-" + run
}

// namePart is s in the characters Docker takes in a container's name.
func namePart(s string) string {
	return strings.Trim(outsideNames.ReplaceAllString(strings.ToLower(s), "-"), "._-")
}

// checkout returns the folder of the repository around dir and the branch it
// has checked out. Both are empty outside a repository, and the branch is
// empty while HEAD is detached.
func checkout(dir string) (folder, branch string) {
	for {
		head, err := os.ReadFile(filepath.Join(dir, ".git", "HEAD"))
		if err == nil {
			if ref, ok := strings.CutPrefix(string(head), "ref: refs/heads/"); ok {
				branch = strings.TrimSpace(ref)
			}
			return filepath.Base(dir), branch
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ""
		}
		dir = parent
	}
}

// ownContainerName is containerName for this binary, read from its working
// directory, which go test sets to the package's folder.
func ownContainerName(dialect string) string {
	dir, err := os.Getwd()
	if err != nil {
		dir = string(filepath.Separator)
	}
	return containerName(dir, dialect, runID)
}
