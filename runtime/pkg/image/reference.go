package image

import (
	"fmt"
	"strings"
)

// ImageReference is the normalized form used for pull routing and local store keys.
type ImageReference struct {
	RegistryHost     string
	Repository       string
	Tag              string
	StoreName        string
	ExplicitRegistry bool
}

func ParseImageReference(ref string) (ImageReference, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ImageReference{}, fmt.Errorf("image ref is empty")
	}
	if strings.Contains(ref, "://") {
		return ImageReference{}, fmt.Errorf("image ref must not include a URL scheme")
	}

	name := ref
	tag := "latest"
	lastSlash := strings.LastIndexByte(ref, '/')
	lastColon := strings.LastIndexByte(ref, ':')
	if lastColon > lastSlash {
		name = ref[:lastColon]
		tag = ref[lastColon+1:]
		if tag == "" {
			return ImageReference{}, fmt.Errorf("image tag is empty")
		}
	}
	if name == "" {
		return ImageReference{}, fmt.Errorf("image name is empty")
	}
	if err := validateImageName(name); err != nil {
		return ImageReference{}, err
	}
	if err := validateImageTag(tag); err != nil {
		return ImageReference{}, err
	}

	first := name
	remainder := name
	if i := strings.IndexByte(name, '/'); i >= 0 {
		first = name[:i]
		remainder = name[i+1:]
	}
	if remainder == "" {
		return ImageReference{}, fmt.Errorf("image repository is empty")
	}

	explicit := isExplicitRegistry(first)
	if explicit {
		return ImageReference{
			RegistryHost:     normalizeRegistryHost(first),
			Repository:       remainder,
			Tag:              tag,
			StoreName:        normalizeRegistryHost(first) + "/" + remainder,
			ExplicitRegistry: true,
		}, nil
	}

	repo := name
	if !strings.Contains(repo, "/") {
		repo = "library/" + repo
	}
	return ImageReference{
		RegistryHost: "docker.io",
		Repository:   repo,
		Tag:          tag,
		StoreName:    name,
	}, nil
}

func parseImageRef(ref string) (name, tag string, err error) {
	parsed, err := ParseImageReference(ref)
	if err != nil {
		return "", "", err
	}
	return parsed.StoreName, parsed.Tag, nil
}

func isExplicitRegistry(first string) bool {
	return first == "localhost" || strings.Contains(first, ".") || strings.Contains(first, ":")
}

func normalizeRegistryHost(registry string) string {
	registry = strings.TrimSpace(registry)
	registry = strings.TrimPrefix(registry, "https://")
	registry = strings.TrimPrefix(registry, "http://")
	registry = strings.TrimSuffix(registry, "/")
	return strings.ToLower(registry)
}

func validateImageName(name string) error {
	if strings.ContainsRune(name, 0) || strings.Contains(name, "\\") || strings.HasPrefix(name, "/") {
		return fmt.Errorf("invalid image name %q", name)
	}
	for i, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("invalid image name %q", name)
		}
		if i > 0 && strings.Contains(part, ":") {
			return fmt.Errorf("invalid image name %q", name)
		}
	}
	return nil
}

func validateImageTag(tag string) error {
	if strings.ContainsRune(tag, 0) || strings.Contains(tag, "/") || strings.Contains(tag, "\\") {
		return fmt.Errorf("invalid image tag %q", tag)
	}
	return nil
}
