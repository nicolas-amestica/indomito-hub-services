package main

import (
	"context"
	"strings"
	"testing"
)

func TestRunRejectsInvalidNotificationBeforeConfiguration(t *testing.T) {
	const valid = `{"requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","responseVersion":5,"decisionVersion":3}`
	for name, body := range map[string]string{
		"invalid ID":      strings.Replace(valid, "01ARZ3NDEKTSV4RRFFQ69G5FAV", "private-marker", 1),
		"wrong case":      strings.Replace(valid, "requestId", "RequestId", 1),
		"null":            strings.Replace(valid, ":5", ":null", 1),
		"zero":            strings.Replace(valid, ":5", ":0", 1),
		"negative":        strings.Replace(valid, ":5", ":-1", 1),
		"fraction":        strings.Replace(valid, ":5", ":5.5", 1),
		"overflow":        strings.Replace(valid, ":5", ":18446744073709551616", 1),
		"trailing object": valid + "{}",
		"duplicate":       strings.TrimSuffix(valid, "}") + `,"decisionVersion":3}`,
		"extra":           strings.TrimSuffix(valid, "}") + `,"recipient":"private-marker"}`,
		"oversize":        valid + strings.Repeat(" ", maxNotificationBytes),
	} {
		t.Run(name, func(t *testing.T) {
			var stderr strings.Builder
			exit := run(context.Background(), strings.NewReader(body), &stderr, func(string) string {
				t.Fatal("invalid notification reached configuration")
				return ""
			})
			if exit != exitInvalid || stderr.String() != "invalid notification\n" {
				t.Fatalf("expected generic invalid notification error and exit %d, got exit %d", exitInvalid, exit)
			}
		})
	}
}

func TestRunRequiresExplicitLoopbackEndpoint(t *testing.T) {
	const valid = `{"requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","responseVersion":5,"decisionVersion":3}`
	for _, endpoint := range []string{"", "https://dynamodb.us-east-1.amazonaws.com"} {
		var stderr strings.Builder
		exit := run(context.Background(), strings.NewReader(valid), &stderr, func(key string) string {
			if key == "DYNAMODB_LOCAL_ENDPOINT" {
				return endpoint
			}
			return "synthetic_table"
		})
		if exit != exitUnavailable || stderr.String() != "resolution unavailable\n" {
			t.Fatalf("expected generic unavailable error and exit %d, got exit %d", exitUnavailable, exit)
		}
	}
}
