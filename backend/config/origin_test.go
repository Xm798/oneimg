package config

import "testing"

func TestAllowsOrigin(t *testing.T) {
	for _, tc := range []struct {
		appURL, origin string
		want           bool
	}{
		{"https://img.example.com", "", true},
		{"https://img.example.com", "https://img.example.com", true},
		{"HTTPS://IMG.example.com/", "https://img.EXAMPLE.com", true},
		{"https://img.example.com", "http://img.example.com", false},
		{"https://img.example.com", "https://img.example.com:8443", false},
		{"https://img.example.com", "http://localhost:3000", false},
		{"https://img.example.com", "null", false},
		{"http://localhost:8080", "http://127.0.0.1:3000", true},
		{"http://localhost:8080", "http://[::1]:3000", true},
		{"http://localhost:8080", "https://example.com", false},
		{"127.0.0.1:8080", "http://localhost:3000", false},
		{"", "null", false},
	} {
		if got := (&Config{AppURL: tc.appURL}).AllowsOrigin(tc.origin); got != tc.want {
			t.Errorf("APP_URL %q: AllowsOrigin(%q) = %v, want %v", tc.appURL, tc.origin, got, tc.want)
		}
	}
}

func TestAppURLValidation(t *testing.T) {
	for value, valid := range map[string]bool{
		"http://localhost:8080": true, "https://img.example.com": true, "https://img.example.com/": true,
		"HTTPS://img.example.com": true, "http://192.0.2.1:8080": true, "http://[::1]:8080": true,
		"127.0.0.1:8080": false, "localhost:8080": false, "img.example.com": false,
		"//img.example.com": false, "ftp://img.example.com": false, "http://": false, "http://:8080": false,
	} {
		configEnvironment(t, map[string]string{"APP_URL": value})
		cfg, err := parseEnvironment()
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.validate(); (err == nil) != valid {
			t.Errorf("APP_URL %q: error = %v, want valid = %v", value, err, valid)
		}
	}
}
