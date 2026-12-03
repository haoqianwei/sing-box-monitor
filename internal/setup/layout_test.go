package setup

import "testing"

func TestConfigDirectory(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"systemd flags", []string{"sing-box", "run", "-D", "/var/lib/sing-box", "-C", "/etc/sing-box/conf"}, "/etc/sing-box/conf"},
		{"relative flag", []string{"sing-box", "run", "--config-directory=conf"}, "/var/lib/sing-box/conf"},
		{"single config", []string{"sing-box", "run", "-c", "config.json"}, ""},
		{"multiple directories", []string{"sing-box", "run", "-C", "a", "-C", "b"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := configDirectory(tt.args, "/var/lib/sing-box")
			if got != tt.want || (err != nil) != (tt.want == "") {
				t.Fatalf("got (%q, %v), want %q", got, err, tt.want)
			}
		})
	}
}
