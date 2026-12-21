package dynamolocal

import "testing"

func TestDynamoDBLocalEndpointGuard(t *testing.T) {
	for _, address := range []string{"http://127.0.0.1:8000", "http://[::1]:8000"} {
		if _, err := NewClient(address); err != nil {
			t.Fatal("loopback rejected")
		}
	}
	for _, address := range []string{"https://127.0.0.1:8000", "http://localhost:8000", "http://127.0.0.1@external.test:8000",
		"http://192.0.2.1:8000", "http://127.0.0.1:8000/proxy", "http://localhost:8000?endpoint=external.test", "", "http://127.0.0.1:0", "http://127.0.0.1:65536", "http://127.0.0.1:8000/%2F"} {
		if _, err := NewClient(address); err == nil {
			t.Fatal("nonlocal or ambiguous endpoint accepted")
		}
	}
}
