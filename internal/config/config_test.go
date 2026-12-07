package config

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestDefaults(t *testing.T) {
	c, err := Parse("serve", nil, env(map[string]string{"NEARAI_API_KEY": " sk-1 \n"}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != "127.0.0.1:3302" || !slices.Equal(c.Models, []string{"z-ai/glm-5.3-flash"}) ||
		c.Provenance != "enforce" || c.Receipts != "log" || c.APIKey != "sk-1" {
		t.Errorf("defaults: %+v", c)
	}
}

func TestFlagsOverrideEnv(t *testing.T) {
	c, err := Parse("serve", []string{"-models", " a , b ,", "-listen", "127.0.0.1:9"},
		env(map[string]string{"NEARAI_API_KEY": "k", "NEAR_PROXY_MODELS": "env-model", "NEAR_PROXY_LISTEN": "127.0.0.1:8"}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Models, []string{"a", "b"}) || c.Listen != "127.0.0.1:9" {
		t.Errorf("%+v", c)
	}
}

func TestAPIKey(t *testing.T) {
	file := filepath.Join(t.TempDir(), "key")
	os.WriteFile(file, []byte("sk-file\n"), 0o600)

	c, err := Parse("serve", nil, env(map[string]string{"NEARAI_API_KEY_FILE": file}), io.Discard)
	if err != nil || c.APIKey != "sk-file" {
		t.Errorf("key file: %q %v", c.APIKey, err)
	}
	c, _ = Parse("serve", nil, env(map[string]string{"NEARAI_API_KEY_FILE": file, "NEARAI_API_KEY": "sk-env"}), io.Discard)
	if c.APIKey != "sk-env" {
		t.Errorf("env should take precedence, got %q", c.APIKey)
	}
	if _, err := Parse("serve", nil, env(nil), io.Discard); err == nil {
		t.Error("serve without a key should fail")
	}
	if _, err := Parse("verify", nil, env(nil), io.Discard); err != nil {
		t.Errorf("verify needs no key: %v", err)
	}
}

func TestInvalid(t *testing.T) {
	for _, args := range [][]string{
		{"-provenance", "off"},
		{"-receipts", "enforce"},
		{"-log-format", "xml"},
		{"-models", " , "},
		{"-attestation-ttl", "1s"},
		{"extra"},
	} {
		if _, err := Parse("verify", args, env(nil), io.Discard); err == nil {
			t.Errorf("%v: want error", args)
		}
	}
}
