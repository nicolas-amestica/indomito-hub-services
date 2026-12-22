// Command private-resolution consumes one trusted private-resolution notification from stdin.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/dynamolocal"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/persistence"
)

const (
	exitInvalid          = 2
	exitConflict         = 3
	exitUnavailable      = 4
	maxNotificationBytes = 1024
)

type notification struct {
	requestID                        privacy.Ref
	responseVersion, decisionVersion uint64
}

func readNotification(input io.Reader) (notification, error) {
	raw, err := io.ReadAll(io.LimitReader(input, maxNotificationBytes+1))
	if err != nil || len(raw) > maxNotificationBytes {
		return notification{}, privacy.Invalid
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if start, err := decoder.Token(); err != nil || start != json.Delim('{') {
		return notification{}, privacy.Invalid
	}
	var event notification
	seen := make(map[string]bool, 3)
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		if err != nil || !ok || seen[name] {
			return notification{}, privacy.Invalid
		}
		seen[name] = true
		var field any
		switch name {
		case "requestId":
			field = &event.requestID
		case "responseVersion":
			field = &event.responseVersion
		case "decisionVersion":
			field = &event.decisionVersion
		default:
			return notification{}, privacy.Invalid
		}
		if decoder.Decode(field) != nil {
			return notification{}, privacy.Invalid
		}
	}
	if end, err := decoder.Token(); err != nil || end != json.Delim('}') {
		return notification{}, privacy.Invalid
	}
	if _, err := decoder.Token(); err != io.EOF || event.responseVersion == 0 || event.decisionVersion == 0 {
		return notification{}, privacy.Invalid
	}
	id, err := ulid.ParseStrict(string(event.requestID))
	if err != nil || id == (ulid.ULID{}) || id.String() != string(event.requestID) {
		return notification{}, privacy.Invalid
	}
	return event, nil
}

func run(ctx context.Context, input io.Reader, stderr io.Writer, getenv func(string) string) int {
	event, err := readNotification(input)
	if err == nil {
		err = consume(ctx, event, getenv("DYNAMODB_LOCAL_ENDPOINT"), getenv("PRIVACY_TABLE"), getenv("PRIVACY_TRANSITION_TIME_ENDPOINT"))
	}
	switch err {
	case nil:
		return 0
	case privacy.Invalid:
		_, _ = fmt.Fprintln(stderr, "invalid notification")
		return exitInvalid
	case privacy.Conflict:
		_, _ = fmt.Fprintln(stderr, "resolution conflict")
		return exitConflict
	default:
		_, _ = fmt.Fprintln(stderr, "resolution unavailable")
		return exitUnavailable
	}
}

func consume(ctx context.Context, event notification, endpoint, table, timeEndpoint string) error {
	client, err := dynamolocal.NewClient(endpoint)
	if err != nil {
		return privacy.Unavailable
	}
	var store *persistence.DynamoDB
	if timeEndpoint == "" {
		store, err = persistence.NewDynamoDB(client, table)
	} else {
		source, sourceErr := persistence.NewHTTPTransitionTimeSource(timeEndpoint, nil)
		if sourceErr != nil {
			return privacy.Unavailable
		}
		store, err = persistence.NewDynamoDBWithTransitionTime(client, table, source)
	}
	if err != nil {
		return privacy.Unavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return store.ConsumePrivateResolution(ctx, event.requestID, event.responseVersion, event.decisionVersion)
}

func main() {
	os.Exit(run(context.Background(), os.Stdin, os.Stderr, os.Getenv))
}
