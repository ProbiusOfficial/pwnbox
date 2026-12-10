package main

import (
	"testing"

	"github.com/spf13/cobra"
)

func TestParseRunArgs_EqForm(t *testing.T) {
	cmd := &cobra.Command{}
	o, rest, err := parseRunArgs(cmd, []string{"--vm=testvm", "--memory=512m", "-e=FOO=bar", "alpine", "sh"})
	if err != nil {
		t.Fatal(err)
	}
	if o.VMName != "testvm" {
		t.Fatalf("VMName %q", o.VMName)
	}
	if o.MemLimit != "512m" {
		t.Fatalf("MemLimit %q", o.MemLimit)
	}
	if len(o.EnvVars) != 1 || o.EnvVars[0] != "FOO=bar" {
		t.Fatalf("EnvVars %#v", o.EnvVars)
	}
	if len(rest) != 2 || rest[0] != "alpine" || rest[1] != "sh" {
		t.Fatalf("rest %#v", rest)
	}
}

func TestParseRunArgs_RegistryAuthFlags(t *testing.T) {
	cmd := &cobra.Command{}
	o, rest, err := parseRunArgs(cmd, []string{"--registry-username=user", "--registry-password=pass", "example.com/ns/img:latest"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rest) != 1 || rest[0] != "example.com/ns/img:latest" {
		t.Fatalf("rest %#v", rest)
	}
	if o.RegistryUser != "user" || o.RegistryPass != "pass" {
		t.Fatalf("registry auth flags %#v", o)
	}
}

func TestParseCreateArgs_PublishEq(t *testing.T) {
	cmd := &cobra.Command{}
	o, rest, err := parseCreateArgs(cmd, []string{"--publish=8080:80", "nginx"})
	if err != nil {
		t.Fatal(err)
	}
	if len(o.PortPublish) != 1 || o.PortPublish[0] != "8080:80" {
		t.Fatalf("PortPublish %#v", o.PortPublish)
	}
	if len(rest) != 1 || rest[0] != "nginx" {
		t.Fatalf("rest %#v", rest)
	}
}

func TestParseExecArgs_VmEq(t *testing.T) {
	cmd := &cobra.Command{}
	vm, it, rest, err := parseExecArgs(cmd, []string{"--vm=myvm", "-it", "abc", "sh", "-c", "echo"})
	if err != nil {
		t.Fatal(err)
	}
	if vm != "myvm" || !it {
		t.Fatalf("vm=%q interactive=%v", vm, it)
	}
	if len(rest) != 4 || rest[0] != "abc" {
		t.Fatalf("rest %#v", rest)
	}
}

func TestSplitEqFlag(t *testing.T) {
	if _, _, ok := splitEqFlag("ubuntu:22.04"); ok {
		t.Fatal("image tags must not split")
	}
	k, v, ok := splitEqFlag("--cpus=2")
	if !ok || k != "--cpus" || v != "2" {
		t.Fatalf("got %q %q %v", k, v, ok)
	}
}

func TestParseRunArgs_Internet(t *testing.T) {
	cmd := &cobra.Command{}
	o, rest, err := parseRunArgs(cmd, []string{"--internet", "--network=mynet", "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	if !o.Internet {
		t.Fatal("expected Internet=true")
	}
	if len(rest) != 1 || rest[0] != "alpine" {
		t.Fatalf("rest %#v", rest)
	}
}

func TestParseRunArgs_InternetEq(t *testing.T) {
	cmd := &cobra.Command{}
	o, _, err := parseRunArgs(cmd, []string{"--internet=true", "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	if !o.Internet {
		t.Fatal("expected Internet=true with =true form")
	}
}

func TestParseRunArgs_InternetDefault(t *testing.T) {
	cmd := &cobra.Command{}
	o, _, err := parseRunArgs(cmd, []string{"alpine"})
	if err != nil {
		t.Fatal(err)
	}
	if o.Internet {
		t.Fatal("expected Internet=false by default")
	}
}

func TestParseFloatStrict(t *testing.T) {
	valid, err := parseFloat("1.5")
	if err != nil {
		t.Fatal(err)
	}
	if valid != 1.5 {
		t.Fatalf("parseFloat = %v", valid)
	}

	for _, input := range []string{"", "1.5cpu", "NaN", "+Inf", "0", "-1"} {
		if _, err := parseFloat(input); err == nil {
			t.Fatalf("parseFloat(%q) succeeded, want error", input)
		}
	}
}

func TestParseMemoryStrict(t *testing.T) {
	tests := map[string]int64{
		"512m": 512 * 1024 * 1024,
		"1.5G": int64(1.5 * 1024 * 1024 * 1024),
		"64K":  64 * 1024,
		"4096": 4096,
	}
	for input, want := range tests {
		got, err := parseMemory(input)
		if err != nil {
			t.Fatalf("parseMemory(%q): %v", input, err)
		}
		if got != want {
			t.Fatalf("parseMemory(%q) = %d, want %d", input, got, want)
		}
	}

	for _, input := range []string{"", "512mb", "1x", "m", "1.2", "1 m", "NaNG", "0", "-1M"} {
		if _, err := parseMemory(input); err == nil {
			t.Fatalf("parseMemory(%q) succeeded, want error", input)
		}
	}
}
