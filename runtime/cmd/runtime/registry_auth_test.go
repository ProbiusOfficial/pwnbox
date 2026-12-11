package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"pwnbox/runtime/pkg/image"
)

func TestRegistryAuthFromFlagsUsesStdinAndImageRegistry(t *testing.T) {
	oldInput := passwordInput
	passwordInput = bytes.NewBufferString("secret\n")
	t.Cleanup(func() { passwordInput = oldInput })

	auth, err := registryAuthFromFlags("example.com/lab/pwn-challenge:latest", "test-user", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if auth.Registry != "example.com" || auth.Username != "test-user" || auth.Password != "secret" {
		t.Fatalf("auth = %#v", auth)
	}
}

func TestCreateRequestIncludesTransientRegistryAuth(t *testing.T) {
	req, err := createRequestFromRunOpts(runCreateOpts{
		RegistryUser: "user",
		RegistryPass: "pass",
	}, []string{"example.com/lab/pwn-challenge:latest"})
	if err != nil {
		t.Fatal(err)
	}
	if req.RegistryAuth == nil {
		t.Fatal("expected transient registry auth")
	}
	if req.RegistryAuth.Registry != "example.com" || req.RegistryAuth.Password != "pass" {
		t.Fatalf("registry auth = %#v", req.RegistryAuth)
	}
}

func TestLoginLogoutCommandsPersistPrivateAuth(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_HOME", filepath.Join(home, ".helloctf"))
	oldInput := passwordInput
	passwordInput = bytes.NewBufferString("secret\n")
	t.Cleanup(func() { passwordInput = oldInput })

	login := newLoginCommand()
	login.SetArgs([]string{"example.com", "-u", "test-user", "--password-stdin"})
	if err := login.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	auths, err := image.LoadRegistryAuths("")
	if err != nil {
		t.Fatal(err)
	}
	if got := image.RegistryAuthFor(auths, "example.com"); got == nil || got.Username != "test-user" || got.Password != "secret" {
		t.Fatalf("saved auth = %#v", got)
	}
	authPath := filepath.Join(home, ".helloctf", "registry-auth.json")
	if info, err := os.Stat(authPath); err != nil {
		t.Fatal(err)
	} else if got := info.Mode().Perm(); runtime.GOOS != "windows" && got != 0600 {
		t.Fatalf("auth file mode = %o, want 0600", got)
	}

	logout := newLogoutCommand()
	logout.SetArgs([]string{"example.com"})
	if err := logout.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	auths, err = image.LoadRegistryAuths("")
	if err != nil {
		t.Fatal(err)
	}
	if got := image.RegistryAuthFor(auths, "example.com"); got != nil {
		t.Fatalf("auth still present: %#v", got)
	}
}
