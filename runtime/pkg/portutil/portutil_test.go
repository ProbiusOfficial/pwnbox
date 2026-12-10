package portutil

import "testing"

func TestParsePortPublish(t *testing.T) {
	tests := []struct {
		input     string
		wantHost  int
		wantCont  int
		wantProto string
		wantErr   bool
	}{
		{"8080:80", 8080, 80, "tcp", false},
		{"8080:80/tcp", 8080, 80, "tcp", false},
		{"9090:53/udp", 9090, 53, "udp", false},
		{" 443:443 ", 443, 443, "tcp", false},
		{"", 0, 0, "", true},
		{"8080", 0, 0, "", true},
		{"0:80", 0, 0, "", true},
		{"70000:80", 0, 0, "", true},
		{"80:70000", 0, 0, "", true},
		{"abc:80", 0, 0, "", true},
	}
	for _, tt := range tests {
		hp, cp, proto, err := ParsePortPublish(tt.input)
		if tt.wantErr {
			if err == nil {
				t.Errorf("ParsePortPublish(%q) expected error", tt.input)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParsePortPublish(%q) unexpected error: %v", tt.input, err)
			continue
		}
		if hp != tt.wantHost || cp != tt.wantCont || proto != tt.wantProto {
			t.Errorf("ParsePortPublish(%q) = (%d,%d,%q) want (%d,%d,%q)",
				tt.input, hp, cp, proto, tt.wantHost, tt.wantCont, tt.wantProto)
		}
	}
}

func TestParsePortPublishAllowAuto(t *testing.T) {
	hp, cp, proto, err := ParsePortPublishAllowAuto("0:80")
	if err != nil {
		t.Fatalf("ParsePortPublishAllowAuto unexpected error: %v", err)
	}
	if hp != 0 || cp != 80 || proto != "tcp" {
		t.Fatalf("ParsePortPublishAllowAuto = (%d,%d,%q)", hp, cp, proto)
	}
	if _, _, _, err := ParsePortPublishAllowAuto("-1:80"); err == nil {
		t.Fatal("ParsePortPublishAllowAuto(-1:80) expected error")
	}
}
