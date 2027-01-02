package sshconfig

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"hostdb/internal/configtext"
	"hostdb/internal/store"
)

func Check(ctx context.Context, ssh, manual, generated string, hosts []store.Host, report func(check, detail string, err error), skip func(check, detail string)) {
	want, err := Generate(hosts)
	if err != nil {
		report("Generated config", "", err)
		return
	}
	report("Generated config", "Current at "+generated, checkGeneratedConfig(generated, want))
	if ssh == "" {
		return
	}

	dir, err := os.MkdirTemp("", "hostdb-check-*")
	if err != nil {
		report("OpenSSH evaluation", "", err)
		return
	}
	defer os.RemoveAll(dir)
	snapshot := configSnapshot{
		dir: dir, base: filepath.Dir(manual), generated: generated,
		copies: map[string]string{}, visiting: map[string]bool{},
	}
	userConfig, err := snapshot.copy(manual)
	switch {
	case err != nil:
		report("Include", "", err)
	case snapshot.included:
		report("Include", "Found in "+manual, nil)
	case snapshot.unresolvedInclude != "":
		skip("Include", snapshot.unresolvedInclude)
	default:
		report("Include", "", fmt.Errorf("no Include for %q found in %q", generated, manual))
	}
	if snapshot.skipReason != "" {
		skip("Effective settings", snapshot.skipReason)
		userConfig = ""
	}

	baseline := filepath.Join(dir, "host.conf")
	checked := 0
	for _, host := range hosts {
		if err := ctx.Err(); err != nil {
			report("OpenSSH evaluation", "", err)
			return
		}
		config, err := Generate([]store.Host{host})
		if err != nil {
			report("Generated host options", "", err)
			return
		}
		if err := os.WriteFile(baseline, config, 0600); err != nil {
			report("OpenSSH evaluation", "", err)
			return
		}
		expected, err := effective(ctx, ssh, baseline, host.Name)
		if err != nil {
			report("Generated host options", "", fmt.Errorf("OpenSSH rejected settings for %q: %w", host.Name, err))
			continue
		}
		if userConfig == "" || !snapshot.included {
			continue
		}
		names := append([]string{host.Name}, host.Aliases...)
		for _, name := range names {
			actual, err := effective(ctx, ssh, userConfig, name)
			if err != nil {
				report("Effective settings", "", fmt.Errorf("OpenSSH could not evaluate %q: %w", name, err))
				// Other names may hit different blocks, but a parse error can
				// otherwise produce thousands of identical diagnostics.
				userConfig = ""
				break
			}
			if keys := differentOptions(host, expected, actual); len(keys) != 0 {
				report("Effective settings", "", fmt.Errorf("%q differs from the generated config for %s", name, strings.Join(keys, ", ")))
			} else {
				checked++
			}
		}
	}
	if checked > 0 {
		report("Matching names", fmt.Sprintf("%d canonical names and aliases match", checked), nil)
	}
}

func checkGeneratedConfig(path string, want []byte) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("generated SSH config %q: %w (run hostdb ssh sync)", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("generated SSH config %q is not a regular file", path)
	}
	var issues []error
	if info.Mode().Perm()&0077 != 0 {
		issues = append(issues, fmt.Errorf("generated SSH config %q is accessible to other users", path))
	}
	current, err := readConfig(path)
	if err != nil {
		issues = append(issues, err)
	} else if !bytes.Equal(current, want) {
		issues = append(issues, fmt.Errorf("generated SSH config %q is stale (run hostdb ssh sync)", path))
	}
	return errors.Join(issues...)
}

func effective(ctx context.Context, ssh, config, name string) (map[string][]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ssh, "-G", "-T", "-F", config, "-o", "CanonicalizeHostname=no", "--", name)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	result := map[string][]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if key, value, ok := strings.Cut(line, " "); ok {
			result[key] = append(result[key], value)
		}
	}
	return result, nil
}

func differentOptions(h store.Host, expected, actual map[string][]string) []string {
	keys := []string{"hostname", "port"}
	if h.User != "" {
		keys = append(keys, "user")
	}
	seen := map[string]bool{}
	for _, opt := range h.Options {
		key := strings.ToLower(opt.Name)
		switch key {
		case "pubkeyacceptedkeytypes":
			key = "pubkeyacceptedalgorithms"
		case "hostbasedkeytypes":
			key = "hostbasedacceptedalgorithms"
		case "challengeresponseauthentication":
			key = "kbdinteractiveauthentication"
		case "proxycommand", "proxyjump":
			if !seen["proxycommand"] && !seen["proxyjump"] {
				keys = append(keys, "proxycommand", "proxyjump")
				seen["proxycommand"], seen["proxyjump"] = true, true
			}
			continue
		case "canonicalizehostname":
			// A command-line override prevents DNS lookups during diagnostics.
			continue
		}
		if !seen[key] {
			keys = append(keys, key)
			seen[key] = true
		}
	}

	var differences []string
	for _, key := range keys {
		want, got := expected[key], actual[key]
		match := slices.Equal(want, got)
		if key == "identityfile" || key == "certificatefile" {
			remaining := want
			for _, value := range got {
				if len(remaining) != 0 && remaining[0] == value {
					remaining = remaining[1:]
				}
			}
			match = len(remaining) == 0
		}
		if !match {
			differences = append(differences, key)
		}
	}
	return differences
}

// Snapshot the user's Include tree with rewritten paths. Keep checking
// Includes even when we cannot evaluate the full configuration with ssh -G.
type configSnapshot struct {
	dir, base, generated string
	copies               map[string]string
	visiting             map[string]bool
	included             bool
	skipReason           string
	unresolvedInclude    string
}

func (s *configSnapshot) skipEvaluation(reason string) {
	if s.skipReason == "" {
		s.skipReason = reason
	}
}

var (
	configKeyword       = regexp.MustCompile("^[A-Za-z][A-Za-z0-9]*$")
	matchPattern        = regexp.MustCompile(`^[a-zA-Z0-9_.*?!,:/@%+-]+$`)
	errMatchExec        = errors.New("Match exec can run local commands during ssh -G")
	errUnsupportedMatch = errors.New("cannot safely evaluate this Match condition")
)

// Rebuild Match from simple tokens so OpenSSH cannot interpret quoting or
// escapes differently and turn part of an argument into an exec condition.
func safeMatch(value string) (string, error) {
	words, err := configtext.Words(value, false)
	if err != nil {
		return "", err
	}
	if len(words) == 0 {
		return "", errors.New("empty Match condition")
	}
	for i := 0; i < len(words); i++ {
		key, pattern, attached := strings.Cut(words[i], "=")
		criterion := strings.ToLower(strings.TrimPrefix(key, "!"))
		switch criterion {
		case "exec":
			if !attached && i+1 == len(words) {
				return "", errors.New("missing argument for Match exec")
			}
			return "", errMatchExec
		case "all", "canonical", "final":
			if attached {
				return "", errUnsupportedMatch
			}
			if criterion == "all" && (i != len(words)-1 || i > 1) {
				return "", errors.New("invalid combination of Match all with other criteria")
			}
		case "host", "originalhost", "user", "localuser", "tagged", "localnetwork", "command", "sessiontype", "version":
			if !attached {
				i++
				if i == len(words) {
					return "", fmt.Errorf("missing argument for Match %s", criterion)
				}
				pattern = words[i]
			}
			if !matchPattern.MatchString(pattern) {
				return "", errUnsupportedMatch
			}
		default:
			return "", errUnsupportedMatch
		}
	}
	return "Match " + strings.Join(words, " "), nil
}

func readConfig(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("SSH configuration %q must be a regular file", path)
	}
	const limit = 16 * 1024 * 1024
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && len(data) > limit {
		err = fmt.Errorf("SSH configuration %q exceeds %d bytes", path, limit)
	}
	return data, err
}

func (s *configSnapshot) copy(path string) (string, error) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	if s.visiting[path] {
		return "", fmt.Errorf("recursive SSH Include of %q", path)
	}
	if target, ok := s.copies[path]; ok {
		return target, nil
	}
	if len(s.copies) >= 256 || len(s.visiting) >= 16 {
		return "", errors.New("SSH Include tree exceeds the diagnostic limit")
	}
	s.visiting[path] = true
	defer delete(s.visiting, path)
	target := filepath.Join(s.dir, fmt.Sprintf("user-%d.conf", len(s.copies)))
	s.copies[path] = target
	data, err := readConfig(path)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	scan := bufio.NewScanner(bytes.NewReader(data))
	scan.Buffer(make([]byte, 4096), 1024*1024)
	for lineNo := 1; scan.Scan(); lineNo++ {
		line := scan.Text()
		// Reject ambiguous input before handing it to a different parser.
		if strings.ContainsAny(line, "\x00\r\v\f") {
			return "", fmt.Errorf("%s:%d: unexpected control character", path, lineNo)
		}
		key, value := Directive(line)
		if key != "" && !configKeyword.MatchString(key) {
			return "", fmt.Errorf("%s:%d: cannot safely interpret an SSH keyword", path, lineNo)
		}
		switch strings.ToLower(key) {
		case "match":
			match, err := safeMatch(value)
			if err == errMatchExec || err == errUnsupportedMatch {
				s.skipEvaluation(fmt.Sprintf("%s:%d: %s", path, lineNo, err))
				continue
			}
			if err != nil {
				return "", fmt.Errorf("%s:%d: %w", path, lineNo, err)
			}
			out.WriteString(match)
			out.WriteByte('\n')
		case "include":
			words, err := configtext.Words(value, false)
			if err != nil {
				return "", fmt.Errorf("%s:%d: %w", path, lineNo, err)
			}
			if len(words) == 0 {
				return "", fmt.Errorf("%s:%d: empty Include", path, lineNo)
			}
			for _, pattern := range words {
				if strings.ContainsAny(pattern, "%$") || strings.HasPrefix(pattern, "~") && !strings.HasPrefix(pattern, "~/") {
					s.unresolvedInclude = fmt.Sprintf("%s:%d: cannot inspect Include expansion %q", path, lineNo, pattern)
					s.skipEvaluation(s.unresolvedInclude)
					continue
				}
				if strings.HasPrefix(pattern, "~/") {
					pattern = filepath.Join(filepath.Dir(s.base), pattern[2:])
				} else if !filepath.IsAbs(pattern) {
					pattern = filepath.Join(s.base, pattern)
				}
				matches, err := filepath.Glob(pattern)
				if err != nil {
					return "", fmt.Errorf("%s:%d: %w", path, lineNo, err)
				}
				for _, name := range matches {
					if name == s.generated {
						s.included = true
					}
					replacement, err := s.copy(name)
					if err != nil {
						return "", err
					}
					if strings.ContainsAny(replacement, "\r\n\\\"%$") {
						return "", errors.New("temporary path cannot be represented as a literal SSH Include")
					}
					fmt.Fprintf(&out, "Include \"%s\"\n", replacement)
				}
			}
		default:
			out.WriteString(line)
			out.WriteByte('\n')
		}
	}
	if err := scan.Err(); err != nil {
		return "", err
	}
	if err := os.WriteFile(target, []byte(out.String()), 0600); err != nil {
		return "", err
	}
	return target, nil
}
