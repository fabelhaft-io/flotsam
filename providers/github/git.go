package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/fabelhaft-io/flotsam/pkg/provider"
)

// errNotFound means git couldn't find the repository. For a wiki that means it
// was never created: GitHub reports has_wiki for every repository with the
// wiki turned on, whether it has pages or not.
var errNotFound = errors.New("repository not found")

// zipAttributes makes the zip hold exactly the files git stores. By default,
// git archive follows the .gitattributes of the repository, which can leave
// files out without any message (export-ignore), change their contents
// (export-subst, text, eol, ident, working-tree-encoding) or run a command from
// the user's git configuration (filter).
const zipAttributes = "* -export-ignore -export-subst -filter -text -eol -ident -working-tree-encoding\n"

// saveGit mirrors the repository at cloneURL and writes it to bundlePath as a
// git bundle: one file holding every branch and tag, which `git clone` reads
// directly. Unless zipPath is empty, it also writes the files of the default
// branch there, from the same clone, so both always match. A repository
// without any commits has neither and is skipped.
//
// The clone goes to a temporary directory that is removed afterwards. The
// files are streamed into the snapshot, so large repositories never have to
// fit in memory.
func (github *GitHub) saveGit(ctx context.Context, snapshot provider.Snapshot, cloneURL, bundlePath, zipPath string) error {
	directory, err := os.MkdirTemp("", "flotsam-git-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(directory) }()

	environment := github.gitEnvironment(cloneURL)
	// "--" keeps a URL that starts with "-" from being read as an option.
	if err := runGit(ctx, environment, nil, "clone", "--mirror", "--quiet", "--", cloneURL, directory); err != nil {
		return err
	}
	var references bytes.Buffer
	if err := runGit(ctx, environment, &references, "-C", directory, "for-each-ref", "--count=1"); err != nil {
		return err
	}
	if references.Len() == 0 {
		github.logger.Info("repository has no commits, so there is no bundle", "path", bundlePath)
		return nil
	}
	if err := writeGitOutput(ctx, snapshot, bundlePath, environment, "-C", directory, "bundle", "create", "--quiet", "-", "--all"); err != nil {
		return err
	}
	if zipPath == "" {
		return nil
	}

	// HEAD of a mirror is the default branch. It can name a branch that
	// doesn't exist, for example after it was deleted. Then there are no files
	// to save, and the bundle has the other branches, so nothing is missing.
	var exit *exec.ExitError
	err = runGit(ctx, environment, nil, "-C", directory, "rev-parse", "--verify", "--quiet", "HEAD")
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		github.logger.Info("the default branch doesn't exist, so there is no zip", "path", zipPath)
		return nil
	}
	if err != nil {
		return err
	}
	// Attributes in this file win over the repository's own. Git only creates
	// the directory if the user's clone template has it.
	if err := os.MkdirAll(filepath.Join(directory, "info"), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(directory, "info", "attributes"), []byte(zipAttributes), 0o600); err != nil {
		return err
	}
	// Everything goes into one folder named after the repository, so
	// unpacking several zips in one place doesn't mix their files.
	prefix := path.Base(path.Dir(zipPath)) + "/"
	if err := writeGitOutput(ctx, snapshot, zipPath, environment, "-C", directory, "archive", "--format=zip", "--prefix="+prefix, "HEAD"); err != nil {
		return fmt.Errorf("zip: %w", err)
	}
	return nil
}

// writeGitOutput runs git and streams what it prints into the snapshot. If git
// fails, the file is discarded, because it may be cut off in the middle.
func writeGitOutput(ctx context.Context, snapshot provider.Snapshot, path string, environment []string, arguments ...string) error {
	fileContext, discard := context.WithCancel(ctx)
	defer discard()
	writer, err := snapshot.Create(fileContext, path)
	if err != nil {
		return err
	}
	if err := runGit(ctx, environment, writer, arguments...); err != nil {
		discard()
		_ = writer.Close()
		return err
	}
	return writer.Close()
}

// gitEnvironment returns the environment for git commands on cloneURL.
//
// The token is passed as configuration in environment variables, never on the
// command line or in the URL, where it would show up in process lists and in
// the clone's config file. The header is limited to the host being cloned, so
// no other server git talks to sees it. GitHub accepts a token as the
// password of HTTP basic authentication.
//
// Prompts and credential helpers are turned off: flotsam runs unattended, and
// a helper such as Git Credential Manager could otherwise open a login window
// or use another account than the configured token.
func (github *GitHub) gitEnvironment(cloneURL string) []string {
	settings := [][2]string{{"credential.helper", ""}}
	if parsed, err := url.Parse(cloneURL); err == nil && parsed.Host != "" && github.token != "" {
		credentials := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + github.token))
		settings = append(settings, [2]string{
			"http." + parsed.Scheme + "://" + parsed.Host + "/.extraHeader",
			"Authorization: Basic " + credentials,
		})
	}
	environment := append(os.Environ(), "GIT_TERMINAL_PROMPT=0", fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(settings)))
	for index, setting := range settings {
		environment = append(environment,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", index, setting[0]),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", index, setting[1]),
		)
	}
	return environment
}

// runGit runs git with arguments, sending its output to stdout if that isn't
// nil. Errors include what git printed, which says what went wrong.
func runGit(ctx context.Context, environment []string, stdout io.Writer, arguments ...string) error {
	command := exec.CommandContext(ctx, "git", arguments...) //nolint:gosec // fixed git subcommands; no shell is involved
	command.Env = environment
	command.Stdout = stdout
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if strings.Contains(strings.ToLower(message), "not found") {
			return fmt.Errorf("%w: %s", errNotFound, message)
		}
		return fmt.Errorf("%w: %s", err, message)
	}
	return nil
}
