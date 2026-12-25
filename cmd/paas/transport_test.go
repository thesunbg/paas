package main

import "testing"

func TestCheckTransport(t *testing.T) {
	t.Setenv("PAAS_INSECURE_HTTP", "")
	for s, ok := range map[string]bool{
		"https://paas.example.com": true, "http://127.0.0.1:8080": true, "http://localhost:8080": true, "http://[::1]:8080": true,
		"http://paas.example.com": false, "http://10.0.0.5:8080": false, "http://localhost.example.com": false, "paas.example.com": false,
	} {
		if err := checkTransport(s); (err == nil) != ok {
			t.Errorf("%s: %v", s, err)
		}
	}
	t.Setenv("PAAS_INSECURE_HTTP", "1")
	if err := checkTransport("http://10.0.0.5:8080"); err != nil {
		t.Error(err)
	}
}

func TestSavedTokenStaysWithItsServer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("PAAS_TOKEN", "")
	t.Setenv("PAAS_SERVER", "")
	cfg = cliConfig{Server: "https://a.example.com", Token: "secret"}
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if c := loadConfig(); c.Token != "secret" {
		t.Fatalf("%+v", c)
	}
	t.Setenv("PAAS_SERVER", "https://b.example.com")
	if c := loadConfig(); c.Token != "" || c.Server != "https://b.example.com" {
		t.Fatalf("%+v", c)
	}
}
