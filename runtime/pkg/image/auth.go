package image

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	gbconfig "pwnbox/runtime/pkg/config"
)

type RegistryAuth struct {
	Registry string `json:"registry"`
	Username string `json:"username"`
	Password string `json:"password"`
}

func (a RegistryAuth) Normalized() RegistryAuth {
	a.Registry = normalizeRegistryHost(a.Registry)
	return a
}

func DefaultRegistryAuthPath() string {
	return filepath.Join(gbconfig.BaseDir(), "registry-auth.json")
}

func LoadRegistryAuths(path string) ([]RegistryAuth, error) {
	if path == "" {
		path = DefaultRegistryAuthPath()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var file struct {
		Auths []RegistryAuth `json:"auths"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, err
	}
	auths := make([]RegistryAuth, 0, len(file.Auths))
	for _, a := range file.Auths {
		a = a.Normalized()
		if a.Registry == "" || a.Username == "" {
			continue
		}
		auths = append(auths, a)
	}
	return auths, nil
}

func SaveRegistryAuth(path string, auth RegistryAuth) error {
	auth = auth.Normalized()
	if auth.Registry == "" {
		return fmt.Errorf("registry is required")
	}
	if auth.Username == "" {
		return fmt.Errorf("username is required")
	}
	if path == "" {
		path = DefaultRegistryAuthPath()
	}
	auths, err := LoadRegistryAuths(path)
	if err != nil {
		return err
	}
	replaced := false
	for i := range auths {
		if auths[i].Registry == auth.Registry {
			auths[i] = auth
			replaced = true
			break
		}
	}
	if !replaced {
		auths = append(auths, auth)
	}
	return writeRegistryAuths(path, auths)
}

func DeleteRegistryAuth(path, registry string) error {
	registry = normalizeRegistryHost(registry)
	if registry == "" {
		return fmt.Errorf("registry is required")
	}
	if path == "" {
		path = DefaultRegistryAuthPath()
	}
	auths, err := LoadRegistryAuths(path)
	if err != nil {
		return err
	}
	filtered := auths[:0]
	for _, a := range auths {
		if a.Registry != registry {
			filtered = append(filtered, a)
		}
	}
	return writeRegistryAuths(path, filtered)
}

func RegistryAuthFor(auths []RegistryAuth, registry string) *RegistryAuth {
	registry = normalizeRegistryHost(registry)
	for i := range auths {
		a := auths[i].Normalized()
		if a.Registry == registry {
			return &a
		}
	}
	if registry == "registry-1.docker.io" {
		return RegistryAuthFor(auths, "docker.io")
	}
	return nil
}

func writeRegistryAuths(path string, auths []RegistryAuth) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	_ = os.Chmod(filepath.Dir(path), 0700)
	data, err := json.MarshalIndent(struct {
		Auths []RegistryAuth `json:"auths"`
	}{Auths: auths}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		return err
	}
	return os.Chmod(path, 0600)
}
