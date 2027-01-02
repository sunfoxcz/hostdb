package sshconfig

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"hostdb/internal/store"
)

func TestGenerateAdvancedConfig(t *testing.T) {
	hosts := []store.Host{
		{Name: "router-01", Hostname: "198.51.100.20", User: "netops", Port: 2222, Enabled: true, Options: []store.Option{
			{Name: "PubkeyAcceptedAlgorithms", Value: "+ssh-rsa"},
		}},
		{Name: "app-server", Hostname: "app-server.example.com", User: "root", Port: 22, Enabled: true, Aliases: []string{"app-alt", "app-ssh"}, Options: []store.Option{
			{Name: "IdentityFile", Value: "\"~/.ssh/with space\""},
			{Name: "IdentityFile", Value: "~/.ssh/extra"},
		}},
		{Name: "switch-01", Hostname: "192.0.2.85", User: "root", Port: 22, Enabled: true, Options: []store.Option{
			{Name: "PasswordAuthentication", Value: "yes"},
			{Name: "KexAlgorithms", Value: "+diffie-hellman-group1-sha1"},
			{Name: "HostKeyAlgorithms", Value: "+ssh-rsa"},
			{Name: "MACs", Value: "hmac-sha1"},
			{Name: "Ciphers", Value: "aes128-ctr"},
		}},
		{Name: "omitted", Hostname: "omitted", Port: 22},
	}
	want := Header + "\nHost router-01\n    HostName 198.51.100.20\n    User netops\n    Port 2222\n    PubkeyAcceptedAlgorithms +ssh-rsa\n" +
		"\nHost app-server app-alt app-ssh\n    HostName app-server.example.com\n    User root\n    Port 22\n    IdentityFile \"~/.ssh/with space\"\n    IdentityFile ~/.ssh/extra\n" +
		"\nHost switch-01\n    HostName 192.0.2.85\n    User root\n    Port 22\n    PasswordAuthentication yes\n    KexAlgorithms +diffie-hellman-group1-sha1\n    HostKeyAlgorithms +ssh-rsa\n    MACs hmac-sha1\n    Ciphers aes128-ctr\n"
	got, err := Generate(hosts)
	if err != nil || string(got) != want {
		t.Fatalf("generate: %v\n%s", err, got)
	}
	hosts[0].Options = append(hosts[0].Options, store.Option{Name: "IdentityFile", Value: "test\nInclude bad"})
	if _, err := Generate(hosts); err == nil {
		t.Fatal("generator accepted an unsafe database value")
	}
}

func TestSyncAtomicAndPrivate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.d", "hostdb.generated")
	first := []store.Host{{Name: "first", Hostname: "first.example", Port: 22, Enabled: true}}
	next := []store.Host{{Name: "next", Hostname: "next.example", Port: 22, Enabled: true}}
	firstConfig, err := Generate(first)
	if err != nil {
		t.Fatal(err)
	}
	nextConfig, err := Generate(next)
	if err != nil {
		t.Fatal(err)
	}
	if err := Sync(context.Background(), path, first); err != nil {
		t.Fatal(err)
	}
	open, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	if err := Sync(context.Background(), path, next); err != nil {
		t.Fatal(err)
	}
	old, err := io.ReadAll(open)
	if err != nil || !bytes.Equal(old, firstConfig) {
		t.Fatalf("existing reader saw partial replacement: %v, %q", err, old)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, nextConfig) {
		t.Fatalf("new reader did not see complete replacement: %v, %q", err, got)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("bad file mode: %v %v", info, err)
	}
	manual := filepath.Join(dir, "config")
	if err := os.WriteFile(manual, []byte("# manual\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Sync(context.Background(), manual, next); err == nil {
		t.Fatal("overwrote manual config")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := Sync(context.Background(), link, first); err == nil {
		t.Fatal("overwrote a symlink")
	}
}

func TestSafeMatch(t *testing.T) {
	for _, tc := range []struct {
		value, want string
		err         error
	}{
		{"all", "Match all", nil},
		{"final all", "Match final all", nil},
		{"host=app-* user=deploy", "Match host=app-* user=deploy", nil},
		{`host "*.example.org,!dev.example.org" !user admin # comment`, "Match host *.example.org,!dev.example.org !user admin", nil},
		{"originalhost app-* localuser deploy", "Match originalhost app-* localuser deploy", nil},
		{"host exec", "Match host exec", nil},
		{`exec "true"`, "", errMatchExec},
		{`host=app-* !exec="true"`, "", errMatchExec},
		{`host * !ExEc "true"`, "", errMatchExec},
		{`user deploy "exec" true`, "", errMatchExec},
		{`host "app exec true"`, "", errUnsupportedMatch},
		{`host app\ exec true`, "", errUnsupportedMatch},
		{"unknown value", "", errUnsupportedMatch},
	} {
		got, err := safeMatch(tc.value)
		if got != tc.want || err != tc.err {
			t.Errorf("safeMatch(%q) = %q, %v; want %q, %v", tc.value, got, err, tc.want, tc.err)
		}
	}
	for _, value := range []string{"", "host", "exec", "user deploy host", "all host *", `host "app`} {
		if _, err := safeMatch(value); err == nil || err == errUnsupportedMatch {
			t.Errorf("expected a syntax error for Match %q, got %v", value, err)
		}
	}
}
