package http

import "testing"

func TestBasicAuth(t *testing.T) {
	result := basicAuth("x-access-token", "mytoken")
	expected := "eC1hY2Nlc3MtdG9rZW46bXl0b2tlbg=="
	if result != expected {
		t.Errorf("basicAuth() = %q; want %q", result, expected)
	}
}

func TestBasicAuth_EmptyPassword(t *testing.T) {
	result := basicAuth("user", "")
	if result == "" {
		t.Error("basicAuth() should not return empty string")
	}
}
