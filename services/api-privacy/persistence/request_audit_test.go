package persistence

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

func TestReadRequestAuditRef(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(index, outbox item)
		reads  int
		want   error
	}{
		{name: "valid", reads: 2},
		{name: "missing version", change: func(index, _ item) { clear(index) }, reads: 1, want: privacy.NotFound},
		{name: "corrupt reference", change: func(index, _ item) { index["eventRef"] = number(1) }, reads: 1, want: privacy.Unavailable},
		{name: "missing event", change: func(_, outbox item) { clear(outbox) }, reads: 2, want: privacy.Unavailable},
		{name: "corrupt event", change: func(_, outbox item) { outbox["event"] = stringValue("{}") }, reads: 2, want: privacy.Unavailable},
		{name: "unknown event field", change: func(_, outbox item) {
			raw := text(outbox, "event")
			outbox["event"] = stringValue(strings.TrimSuffix(raw, "}") + `,"unexpected":true}`)
		}, reads: 2, want: privacy.Unavailable},
		{name: "duplicate aggregate reference", change: func(_, outbox item) {
			raw := text(outbox, "event")
			outbox["event"] = stringValue(strings.Replace(raw, `"aggregateRef":`,
				`"aggregateRef":"`+string(privacy.NewCorrelation().ID())+`","aggregateRef":`, 1))
		}, reads: 2, want: privacy.Unavailable},
		{name: "duplicate schema version", change: func(_, outbox item) {
			raw := text(outbox, "event")
			outbox["event"] = stringValue(strings.Replace(raw, `"schemaVersion":1`, `"schemaVersion":1,"schemaVersion":1`, 1))
		}, reads: 2, want: privacy.Unavailable},
		{name: "crossed aggregate", reads: 2, want: privacy.Unavailable},
		{name: "crossed version", reads: 2, want: privacy.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt, receipt := fixture(t)
			id, version := receipt.ID, uint64(1)
			switch tc.name {
			case "crossed aggregate":
				id = privacy.NewCorrelation().ID()
			case "crossed version":
				version = 2
			}
			index := requestAuditRow(id, version, receipt.EventID)
			reads := 0
			var outbox item
			store, err := NewDynamoDB(testClient{
				get: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
					reads++
					if !aws.ToBool(input.ConsistentRead) {
						t.Fatal("audit read must be strongly consistent")
					}
					switch reads {
					case 1:
						if text(input.Key, "PK") != "REQUEST#"+string(id) ||
							text(input.Key, "SK") != text(requestAuditKey(id, version), "SK") {
							t.Fatal("expected an exact version key")
						}
						return &dynamodb.GetItemOutput{Item: index}, nil
					case 2:
						if text(input.Key, "PK") != privacyOutboxPK || text(input.Key, "SK") != string(receipt.EventID) {
							t.Fatal("expected an exact outbox key")
						}
						return &dynamodb.GetItemOutput{Item: outbox}, nil
					default:
						t.Fatal("unexpected read")
						return nil, nil
					}
				},
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			rows, err := store.receiptRows(attempt, receipt)
			if err != nil {
				t.Fatal(err)
			}
			outbox = rows[2].Put.Item
			if tc.change != nil {
				tc.change(index, outbox)
			}
			wantRef := receipt.EventID
			if tc.want != nil {
				wantRef = ""
			}
			if got, err := store.ReadRequestAuditRef(context.Background(), id, version); got != wantRef || err != tc.want || reads != tc.reads {
				t.Fatalf("unexpected reference, error or read count: %t, %v, %d", got == wantRef, err, reads)
			}
		})
	}
}
