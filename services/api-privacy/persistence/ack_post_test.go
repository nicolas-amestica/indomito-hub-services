package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

type ackPostProofClient struct {
	DynamoClient
	read func(*dynamodb.TransactGetItemsInput) (*dynamodb.TransactGetItemsOutput, error)
}

func (c ackPostProofClient) TransactGetItems(_ context.Context, in *dynamodb.TransactGetItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactGetItemsOutput, error) {
	return c.read(in)
}

func TestAckPostingRequiresExactProofAndOwnership(t *testing.T) {
	control := key("request", "control")
	receipt := key("request", "receipt")
	const expected = "reserva exacta de esta invocación"
	for _, tc := range []struct {
		name, own, proof string
		readErr          error
		want             error
	}{
		{"exact", expected, expected, nil, nil},
		{"foreign owner", "ajena", expected, nil, privacy.Unavailable},
		{"foreign proof", expected, "ajena", nil, privacy.Unavailable},
		{"missing proof", expected, "", nil, privacy.Unavailable},
		{"failed read", "", "", errors.New("lectura incierta"), privacy.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := ackPostProofClient{read: func(in *dynamodb.TransactGetItemsInput) (*dynamodb.TransactGetItemsOutput, error) {
				if len(in.TransactItems) != 2 || text(in.TransactItems[0].Get.Key, "SK") != "control" ||
					text(in.TransactItems[1].Get.Key, "SK") != "receipt" {
					t.Fatal("la comprobación necesita ambas filas en una lectura transaccional")
				}
				return &dynamodb.TransactGetItemsOutput{Responses: []types.ItemResponse{
					{Item: item{"payload": stringValue(tc.own)}},
					{Item: item{"payload": stringValue(tc.proof)}},
				}}, tc.readErr
			}}
			store, err := NewDynamoDB(client, "synthetic")
			if err != nil {
				t.Fatal(err)
			}
			if err := store.confirmAckPosting(context.Background(), control, receipt, expected); !errors.Is(err, tc.want) {
				t.Fatalf("esperaba %v, obtuve %v", tc.want, err)
			}
		})
	}
}

func TestAckPostDeadlineAnchoredToSample(t *testing.T) {
	started := time.Now().Add(-time.Millisecond)
	latest := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sample := transitionTimeSample{started: started, earliest: latest, latest: latest}
	deadline, err := ackPostDeadline(sample, latest.Add(time.Minute), latest.Add(time.Second), 100*time.Millisecond)
	if err != nil || deadline != started.Add(900*time.Millisecond) {
		t.Fatalf("el plazo debe conservar el ancla monotónica y el vencimiento más próximo: %v", err)
	}
	for _, tc := range []struct {
		name               string
		session, authority time.Duration
		want               privacy.Code
	}{
		{"session_expired", 0, time.Minute, privacy.TokenExpired},
		{"authority_expired", time.Minute, 0, privacy.NotFound},
		{"only_margin_left", time.Minute, 100 * time.Millisecond, privacy.Conflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ackPostDeadline(sample, latest.Add(tc.session), latest.Add(tc.authority), 100*time.Millisecond)
			if !errors.Is(err, tc.want) {
				t.Fatalf("esperaba %v, obtuve %v", tc.want, err)
			}
		})
	}
}
