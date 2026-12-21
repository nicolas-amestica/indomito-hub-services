package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

func TestConsentDecisionRequiresTimelyProof(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	token := privacy.NewCorrelation().ID()
	primary := key("CONSENT_SUBJECT#fixture", "DECISION#OPTIONAL_PHOTO")
	for _, tc := range []struct {
		name  string
		after time.Time
		lost  bool
		proof privacy.Ref
		want  error
	}{
		{name: "confirmed", after: now},
		{name: "lost reply with exact proof", after: now, lost: true, proof: token},
		{name: "lost reply with replaced proof", after: now, lost: true, proof: privacy.NewCorrelation().ID(), want: privacy.Unavailable},
		{name: "lost reply with missing proof", after: now, lost: true, want: privacy.Unavailable},
		{name: "confirmed after expiry", after: now.Add(time.Minute), want: privacy.NotFound},
		{name: "unavailable post-commit time", want: privacy.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := testClient{
				write: func(input *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
					if aws.ToString(input.ClientRequestToken) != string(token) {
						t.Fatal("decision write lacks its exact request token")
					}
					if tc.lost {
						return nil, errors.New("synthetic reply loss")
					}
					return &dynamodb.TransactWriteItemsOutput{}, nil
				},
				get: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
					if !tc.lost || !aws.ToBool(input.ConsistentRead) || text(input.Key, "SK") != text(primary, "SK") {
						t.Fatal("invalid decision confirmation read")
					}
					return &dynamodb.GetItemOutput{Item: item{"token": stringValue(string(tc.proof))}}, nil
				},
			}
			store, err := NewDynamoDBWithTransitionTime(client, "test", func(context.Context) (time.Time, time.Time, error) {
				return tc.after, tc.after, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			state := consentState{
				sample:        transitionTimeSample{started: time.Now(), earliest: now, latest: now},
				authority:     privacy.AuthorityRecord{ValidFrom: now.Add(-time.Minute), ExpiresAt: now.Add(time.Minute)},
				sessionExpiry: now.Add(time.Hour),
			}
			writes := []types.TransactWriteItem{{Put: &types.Put{Item: primary}}}
			if err := store.confirmConsentDecision(context.Background(), state, primary, token, writes); err != tc.want {
				t.Fatalf("decision proof: got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestDecodeConsentEvidenceExactFields(t *testing.T) {
	original := consentEvidence{Record: privacy.Consent{Granted: true}}
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	payload := string(raw)
	var decoded consentEvidence
	if !decodeConsentEvidence(payload, &decoded) || decoded != original {
		t.Fatal("writer payload did not round trip")
	}
	for name, corrupt := range map[string]string{
		"outer alias":             strings.Replace(payload, `"EventID"`, `"eventId"`, 1),
		"missing record field":    strings.Replace(payload, `"Granted":true,`, "", 1),
		"null record field":       strings.Replace(payload, `"Granted":true`, `"Granted":null`, 1),
		"duplicate command field": strings.Replace(payload, `"Grant":false`, `"Grant":true,"Grant":false`, 1),
		"duplicate input field":   strings.Replace(payload, `"expectedVersion":0`, `"expectedVersion":0,"\u0065xpectedVersion":0`, 1),
		"input alias":             strings.Replace(payload, `"policyVersion"`, `"PolicyVersion"`, 1),
		"trailing JSON":           payload + " {}",
	} {
		t.Run(name, func(t *testing.T) {
			var decoded consentEvidence
			if corrupt == payload || decodeConsentEvidence(corrupt, &decoded) {
				t.Fatal("ambiguous or incomplete evidence accepted")
			}
		})
	}
}
