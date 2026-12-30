package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
)

type deliveryFixture struct {
	pk                                                   string
	caseBinding, decisionRow                             item
	current                                              domain.RequestSnapshot
	now                                                  time.Time
	rows                                                 map[string]item
	active, receipt, authority, ack, ackAuth, link, cert item
	manifest, delivery, ackControl, ackAcceptance        item
}

func deliveryRow(t *testing.T, primary item, payload any) item {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	row := key(text(primary, "PK"), text(primary, "SK"))
	row["payload"] = stringValue(string(body))
	return row
}

func deliveryRowIndex(row item) string { return text(row, "PK") + "/" + text(row, "SK") }

func newDeliveryFixture(t *testing.T, mode string, neutral bool, parts int) deliveryFixture {
	t.Helper()
	ref := func() privacy.Ref { return privacy.NewCorrelation().ID() }
	f := deliveryFixture{now: time.Date(2026, 1, 1, 1, 30, 0, 0, time.UTC), rows: make(map[string]item)}
	id, actor, recipient := ref(), ref(), ref()
	f.pk = "REQUEST#" + string(id)
	f.current = domain.RequestSnapshot{
		ID: id, AssignedTo: actor, Scope: privacy.Scope{Subject: ref(), Trip: ref()},
		RequestVersion: privacy.RequestVersion{Right: privacy.Access, State: privacy.Responded, Version: 5, ReceivedAt: f.now.Add(-time.Hour)},
		Decision:       domain.Partial, UpdatedAt: f.now.Add(-time.Minute),
	}
	response := deliveryResponse{
		RequestID: id, Recipient: recipient, Channel: ref(), Subject: f.current.Scope.Subject, Trip: f.current.Scope.Trip,
		Right: f.current.Right, Decision: f.current.Decision, ResponseVersion: 5, DecisionVersion: 3, AuthorityVersion: 2,
		Mode: mode,
	}
	if neutral {
		f.current.Scope, f.current.Decision = privacy.Scope{}, domain.Unverified
		response.Decision, response.Subject, response.Trip = f.current.Decision, "", ""
	}
	identity := deliveryIdentity{RequestID: id, Recipient: recipient, DeliveryID: ref(), Generation: 4, ResponseVersion: 5}
	suffix := string(identity.DeliveryID)
	delivery := privateDelivery{deliveryResponse: response, DeliveryID: identity.DeliveryID, Generation: identity.Generation, Ordinals: []uint64{}}
	var objects []deliveryManifestObject
	if mode != "NONE" {
		response.Plan = ref()
		delivery.deliveryResponse, delivery.ExportID, delivery.ManifestVersion = response, ref(), 6
		delivery.Ordinals = []uint64{1}
		if mode == "PARTS" {
			for i := 2; i <= parts; i++ {
				delivery.Ordinals = append(delivery.Ordinals, uint64(i))
			}
		}
		for _, ordinal := range delivery.Ordinals {
			version, size := string(ref()), uint64(128)
			if parts == maxDeliveryParts {
				version, size = strings.Repeat("/", maxObjectVersionSize), maxDeliveryPartBytes
			}
			objects = append(objects, deliveryManifestObject{
				Ordinal: ordinal, ObjectID: ref(), ReceiptID: ref(),
				deliveryObjectIntegrity: deliveryObjectIntegrity{
					ObjectVersion: version, SizeBytes: size, SHA256: strings.Repeat("ab", 32),
				},
			})
		}
		f.manifest = deliveryRow(t, key(f.pk, "DELIVERY_EXPORT_MANIFEST#"+string(delivery.ExportID)), activeExportManifest{
			deliveryResponse: response, DeliveryID: delivery.DeliveryID, ExportID: delivery.ExportID,
			Generation: delivery.Generation, ManifestVersion: delivery.ManifestVersion, PartCount: uint64(len(objects)),
			Objects: objects, ValidFrom: f.current.UpdatedAt, ExpiresAt: f.now.Add(time.Hour), Status: "READY",
		})
		f.rows[deliveryRowIndex(f.manifest)] = f.manifest
		f.cert = deliveryRow(t, key(f.pk, "DELIVERY_CERTIFICATION#"+suffix), deliveryCertification{delivery, 7, 10, objects, "READY"})
		f.rows[deliveryRowIndex(f.cert)] = f.cert
	}
	start, end := f.now.Add(-time.Hour), f.now.Add(time.Hour)
	if neutral {
		f.authority = deliveryRow(t, key(f.pk, "NEUTRAL_AUTHORITY#"+suffix), neutralDeliveryAuthority{
			deliveryIdentity: identity, Channel: response.Channel, Version: 2, ValidFrom: start, ExpiresAt: end,
		})
	} else {
		primary := transitionAuthorityKey(domain.RequestSnapshot{Claimant: recipient, Scope: f.current.Scope})
		f.authority = deliveryRow(t, primary, privacy.AuthorityRecord{
			Actor: recipient, Scope: f.current.Scope, Kind: privacy.LegalRepresentative, Version: 2, Evidence: ref(),
			ValidFrom: start, ExpiresAt: end, Rights: []privacy.Right{privacy.Access}, Purposes: []privacy.Purpose{},
		})
	}
	ack := deliveryAcknowledgement{
		privateDelivery: delivery, EvidenceID: ref(), AuthenticatedActor: recipient, AuthenticatedInvocation: ref(),
		Issuer: deliveryAckIssuer, Status: "AUTHENTICATED", AcknowledgedAt: f.now.Add(-time.Second),
	}
	for i := 0; i <= len(delivery.Ordinals); i++ {
		receipt := deliveryServiceReceipt{
			deliveryIdentity: identity, Channel: response.Channel, ExportID: delivery.ExportID, ReceiptID: ref(),
			AuthorityVersion: 2, ManifestVersion: delivery.ManifestVersion, Ordinal: uint64(i), Status: confirmedService,
			ConfirmedAt: f.now.Add(-2 * time.Second),
		}
		if i > 0 {
			receipt.ObjectID, receipt.ObjectReceiptID = objects[i-1].ObjectID, objects[i-1].ReceiptID
			receipt.deliveryObjectIntegrity = objects[i-1].deliveryObjectIntegrity
		}
		ack.ServiceReceipts = append(ack.ServiceReceipts, receipt.ReceiptID)
		f.receipt = deliveryRow(t, key(f.pk, fmt.Sprintf("DELIVERY_SERVICE#%s#%d", suffix, i)), receipt)
		f.rows[deliveryRowIndex(f.receipt)] = f.receipt
	}
	f.active = deliveryRow(t, key(f.pk, "DELIVERY_ACTIVE"), activeDelivery{identity, "USABLE"})
	f.link = deliveryRow(t, key(f.pk, "DELIVERY_ACK_LINK#"+suffix), deliveryAcknowledgementLink{identity, ack.EvidenceID})
	f.ack = deliveryRow(t, key(f.pk, "DELIVERY_ACK#"+string(ack.EvidenceID)), ack)
	f.ackAuth = deliveryRow(t, key(f.pk, "DELIVERY_ACK_AUTH#"+string(ack.AuthenticatedInvocation)), deliveryAckAuthorization{
		deliveryIdentity: identity, InvocationID: ack.AuthenticatedInvocation, EvidenceID: ack.EvidenceID,
		AuthenticatedActor: recipient, Channel: response.Channel, AuthorityVersion: response.AuthorityVersion,
		Issuer: deliveryAckIssuer, Permission: "ACK_DELIVERY", AuthenticatedAt: ack.AcknowledgedAt,
	})
	if mode == "NONE" {
		invocation := privacy.Ref("00000000-0000-4000-8000-000000000001")
		release := ackReleasedControl{ackInitialControl{identity, "AVAILABLE", 1}, invocation}
		correlation := privacy.NewCorrelation()
		envelope, err := requesthttp.EncodeAckCreated(ack.AcknowledgedAt, correlation)
		if err != nil {
			t.Fatal(err)
		}
		posting := ackPosting{
			ackPostOwner: ackPostOwner{deliveryIdentity: identity, Session: ref(), Channel: response.Channel,
				Fence: ref(), Invocation: ack.AuthenticatedInvocation, Operation: "ACK_DELIVERY", State: "POSTING",
				ControlNumber: 1, RuntimeInvocation: invocation},
			Reservation: ref(), Correlation: correlation.ID(), ResponseHash: ackPostHash(envelope),
		}
		f.ackControl = deliveryRow(t, ackPostControlKey(f.pk, identity), release)
		f.ackAcceptance = deliveryRow(t, key(f.pk, "DELIVERY_ACK_ACCEPT#"+string(invocation)),
			ackAccepted{Decision: ackSendDecision{Posting: posting, Class: "SUCCESS", ResponseHash: posting.ResponseHash, Permit: true}, Release: release})
		for _, row := range []item{f.ackControl, f.ackAcceptance} {
			f.rows[deliveryRowIndex(row)] = row
		}
	}
	f.delivery = deliveryRow(t, key(f.pk, "DELIVERY#"+suffix), delivery)
	for _, row := range []item{
		f.active, f.authority, f.ack, f.ackAuth, f.link,
		deliveryRow(t, key(f.pk, "DELIVERY_RESPONSE"), response),
		f.delivery,
	} {
		f.rows[deliveryRowIndex(row)] = row
	}
	decision := privateDeliveryDecision{
		RequestID: id, Decision: response.Decision, ResponseVersion: response.ResponseVersion,
		Version: response.DecisionVersion, Mode: mode, Plan: response.Plan, Recipient: recipient, Channel: response.Channel,
	}
	sources := []item{key(f.pk, "DELIVERY_RESPONSE")}
	if neutral {
		sources = append(sources, key(f.pk, "DELIVERY_ACTIVE"))
	}
	sources = append(sources, key(text(f.authority, "PK"), text(f.authority, "SK")))
	reader := deliveryGuardReader{}
	store := DynamoDB{table: aws.String("test")}
	for _, source := range sources {
		reader.guards = append(reader.guards, store.transitionGuard(source, "payload", f.rows[deliveryRowIndex(source)]["payload"]))
	}
	decision.Evidence = &deliveryDecisionEvidence{Source: reader.decisionSource(), Token: ref()}
	f.decisionRow = deliveryRow(t, deliveryDecisionKey(f.pk), decision)
	for _, phase := range []string{"DECISION", "BINDING"} {
		proof := deliveryConfirmation{Digest: decision.digest(), From: f.current.UpdatedAt, Through: f.current.UpdatedAt}
		row := deliveryRow(t, decision.confirmationKey(f.pk, phase), proof)
		f.rows[deliveryRowIndex(row)] = row
	}
	f.rows[deliveryRowIndex(f.decisionRow)] = f.decisionRow
	f.caseBinding = item{"decisionVersion": number(response.DecisionVersion),
		"decisionResponseVersion": number(response.ResponseVersion),
		"decisionDeliveryMode":    stringValue(response.Mode), "decisionDeliveryPlan": stringValue(string(response.Plan)),
		"decisionDeliveryRecipient": stringValue(string(response.Recipient)), "decisionDeliveryChannel": stringValue(string(response.Channel)),
		"decisionBindingToken": stringValue(string(decision.Evidence.Token))}
	return f
}

func TestCloseDeliveryEvidence(t *testing.T) {
	ctx := context.Background()
	coverage := coverageRevision{Revision: 10, ManifestVersion: 7, ResponseVersion: 5}
	for _, mode := range []string{"NONE", "NEUTRAL", "SINGLE", "PARTS"} {
		t.Run(mode, func(t *testing.T) {
			neutral := mode == "NEUTRAL"
			if neutral {
				mode = "NONE"
			}
			f := newDeliveryFixture(t, mode, neutral, 2)
			now := f.now
			var failedRead bool
			var unreadableRow string
			store, err := NewDynamoDBWithTransitionTime(testClient{get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
				if !aws.ToBool(in.ConsistentRead) {
					t.Fatal("expected consistent reads")
				}
				if failedRead || deliveryRowIndex(in.Key) == unreadableRow {
					return nil, errors.New("synthetic unavailable read")
				}
				return &dynamodb.GetItemOutput{Item: f.rows[deliveryRowIndex(in.Key)]}, nil
			}}, "delivery", func(context.Context) (time.Time, time.Time, error) { return now, now, nil })
			if err != nil {
				t.Fatal(err)
			}
			load := func(expected error) {
				t.Helper()
				facts, err := store.closeDeliveryConditions(ctx, f.pk, f.current, f.caseBinding, coverage)
				if err != expected {
					t.Fatalf("expected %v, got %v", expected, err)
				}
				if expected != nil {
					if len(facts.guards) != 0 {
						t.Fatal("rejected evidence returned guards")
					}
					return
				}
				if len(facts.guards) != len(f.rows) || !facts.acknowledgedAt.Before(facts.expiresAt) {
					t.Fatal("missing exact predicates or time bounds")
				}
				for _, guard := range facts.guards {
					check := guard.ConditionCheck
					if check == nil || !reflect.DeepEqual(check.ExpressionAttributeValues[":read"], f.rows[deliveryRowIndex(check.Key)]["payload"]) {
						t.Fatal("predicate did not fence the full payload")
					}
				}
			}
			load(nil)
			if mode == "NONE" {
				var proof ackAccepted
				decodeDeliveryFixture(t, f.ackAcceptance, &proof)
				f.rows[deliveryRowIndex(f.ackControl)] = deliveryRow(t, f.ackControl, proof.Decision)
				load(privacy.Conflict)
				f.rows[deliveryRowIndex(f.ackControl)] = f.ackControl
				for _, target := range []item{f.ackControl, f.ackAcceptance} {
					unreadableRow = deliveryRowIndex(target)
					load(privacy.Conflict)
				}
				unreadableRow = ""
				load(nil)
			}

			for _, field := range []string{"decisionVersion", "decisionResponseVersion", "decisionDeliveryMode", "decisionDeliveryPlan", "decisionDeliveryRecipient", "decisionDeliveryChannel"} {
				original := f.caseBinding[field]
				delete(f.caseBinding, field)
				load(privacy.Conflict)
				f.caseBinding[field] = original
			}
			modeValue := f.caseBinding["decisionDeliveryMode"]
			f.caseBinding["decisionDeliveryMode"] = stringValue("OTHER")
			load(privacy.Conflict)
			f.caseBinding["decisionDeliveryMode"] = modeValue
			planValue := f.caseBinding["decisionDeliveryPlan"]
			f.caseBinding["decisionDeliveryPlan"] = stringValue(string(privacy.NewCorrelation().ID()))
			load(privacy.Conflict)
			f.caseBinding["decisionDeliveryPlan"] = planValue

			responseKey := key(f.pk, "DELIVERY_RESPONSE")
			index := deliveryRowIndex(responseKey)
			original := f.rows[index]
			for _, field := range []string{"decisionDeliveryRecipient", "decisionDeliveryChannel"} {
				changed := maps.Clone(original)
				changed["payload"] = stringValue(strings.ReplaceAll(text(original, "payload"),
					text(f.caseBinding, field), string(privacy.NewCorrelation().ID())))
				f.rows[index] = changed
				load(privacy.Conflict)
			}
			f.rows[index] = original

			for _, row := range f.rows {
				index := deliveryRowIndex(row)
				delete(f.rows, index)
				load(privacy.Conflict)
				f.rows[index] = row
			}
			for _, change := range []struct {
				row      item
				from, to string
			}{
				{f.active, "USABLE", "QUARANTINED"},
				{f.active, `"Generation":4`, `"Generation":3`},
				{f.link, `"ResponseVersion":5`, `"ResponseVersion":4`},
				{f.ack, deliveryAckIssuer, "OPERATOR"},
				{f.ackAuth, deliveryAckIssuer, "OPERATOR"},
				{f.ackAuth, "ACK_DELIVERY", "READ_DELIVERY"},
				{f.ack, "AUTHENTICATED", "RETIRED"},
				{f.ack, `"ResponseVersion":5`, `"ResponseVersion":4`},
				{f.ack, `"DecisionVersion":3`, `"DecisionVersion":4`},
				{f.ack, `"Decision":"`, `"Decision":"OTHER-`},
				{f.ack, `"RequestID":"`, `"RequestID":"OTHER-`},
				{f.ack, `"AuthenticatedActor":"`, `"AuthenticatedActor":"OTHER-`},
				{f.ack, `"Channel":"`, `"Channel":"OTHER-`},
				{f.ack, `"AuthorityVersion":2`, `"AuthorityVersion":1`},
				{f.ack, `"AcknowledgedAt":`, `"AcknowledgedAt":null,"AcknowledgedAt":`},
				{f.receipt, confirmedService, "POSTING"},
				{f.receipt, `"Recipient":"`, `"Recipient":"OTHER-`},
				{f.receipt, `"ReceiptID":"`, `"ReceiptID":"OTHER-`},
				{f.authority, `"Revoked":false`, `"Revoked":true`},
			} {
				payload := text(change.row, "payload")
				broken := strings.Replace(payload, change.from, change.to, 1)
				if broken == payload {
					t.Fatal("invalid fault fixture")
				}
				change.row["payload"] = stringValue(broken)
				load(privacy.Conflict)
				change.row["payload"] = stringValue(payload)
			}
			if mode != "NONE" {
				for _, row := range []item{f.manifest, f.cert, f.receipt} {
					for _, changed := range changedDeliveryIntegrity(t, row) {
						index := deliveryRowIndex(row)
						f.rows[index] = changed
						load(privacy.Conflict)
						f.rows[index] = row
					}
				}
				for _, field := range []string{`"ExportID":"`, `"ManifestVersion":6`, `"Ordinals":[1`} {
					payload := text(f.ack, "payload")
					broken := strings.Replace(payload, field, field+"9", 1)
					f.ack["payload"] = stringValue(broken)
					load(privacy.Conflict)
					f.ack["payload"] = stringValue(payload)
				}
				older := coverage
				older.ManifestVersion--
				if _, err := store.closeDeliveryConditions(ctx, f.pk, f.current, f.caseBinding, older); err != privacy.Conflict {
					t.Fatalf("stale export certification: %v", err)
				}
				replaced := coverage
				replaced.Revision++
				if _, err := store.closeDeliveryConditions(ctx, f.pk, f.current, f.caseBinding, replaced); err != privacy.Conflict {
					t.Fatalf("certification accepted for a different coverage revision: %v", err)
				}
				for _, from := range []string{`"RequestID":"`, `"ManifestVersion":6`, `"ObjectID":"`, `"ReceiptID":"`} {
					payload := text(f.manifest, "payload")
					f.manifest["payload"] = stringValue(strings.Replace(payload, from, from+"9", 1))
					load(privacy.Conflict)
					f.manifest["payload"] = stringValue(payload)
				}
			}
			now = f.now.Add(time.Hour)
			load(privacy.Conflict)
			now = f.now.Add(-3 * time.Second)
			load(privacy.Conflict)
			now = f.now
			failedRead = true
			load(privacy.Unavailable)
		})
	}
}

func TestCloseDeliveryManifestLimits(t *testing.T) {
	f := newDeliveryFixture(t, "PARTS", false, maxDeliveryParts)
	var delivery privateDelivery
	var manifest activeExportManifest
	var cert deliveryCertification
	decodeDeliveryFixture(t, f.delivery, &delivery)
	decodeDeliveryFixture(t, f.manifest, &manifest)
	decodeDeliveryFixture(t, f.cert, &cert)
	identity := deliveryIdentity{RequestID: delivery.RequestID, DeliveryID: delivery.DeliveryID,
		Recipient: delivery.Recipient, Generation: delivery.Generation, ResponseVersion: delivery.ResponseVersion}
	if !delivery.matches(delivery.deliveryResponse, identity) || !manifest.matches(delivery) ||
		len(text(deliveryRow(t, f.manifest, manifest), "payload")) > maxExportListPayload ||
		len(text(deliveryRow(t, f.cert, cert), "payload")) > maxExportListPayload {
		t.Fatal("maximum supported manifest must fit the delivery guards")
	}
	for _, change := range []func(*deliveryManifestObject){
		func(o *deliveryManifestObject) { o.Ordinal = manifest.Objects[0].Ordinal },
		func(o *deliveryManifestObject) { o.ObjectID = manifest.Objects[0].ObjectID },
		func(o *deliveryManifestObject) { o.ReceiptID = manifest.Objects[0].ReceiptID },
		func(o *deliveryManifestObject) { o.ObjectVersion = "" },
		func(o *deliveryManifestObject) { o.ObjectVersion = "null" },
		func(o *deliveryManifestObject) { o.ObjectVersion += "v" },
		func(o *deliveryManifestObject) { o.ObjectVersion = "version with spaces" },
		func(o *deliveryManifestObject) { o.SizeBytes = 0 },
		func(o *deliveryManifestObject) { o.SizeBytes = maxDeliveryPartBytes + 1 },
		func(o *deliveryManifestObject) { o.SHA256 = o.SHA256[1:] },
		func(o *deliveryManifestObject) { o.SHA256 = strings.Repeat("gg", 32) },
		func(o *deliveryManifestObject) { o.SHA256 = strings.ToUpper(o.SHA256) },
	} {
		last := &manifest.Objects[maxDeliveryParts-1]
		original := *last
		change(last)
		if manifest.matches(delivery) {
			t.Fatal("invalid manifest object accepted")
		}
		*last = original
	}
	for _, char := range []string{`"`, `\`, "<", ">", "&"} {
		object := manifest.Objects[0]
		object.ObjectVersion = strings.Repeat(char, maxObjectVersionSize)
		if object.valid() {
			t.Fatalf("accepted version with escaping character %q", char)
		}
	}
	delivery.Ordinals = append(delivery.Ordinals, maxDeliveryParts+1)
	if delivery.matches(delivery.deliveryResponse, identity) {
		t.Fatal("delivery above the supported part count accepted")
	}
}

func TestDeliveryDecisionBindingVersions(t *testing.T) {
	f := newDeliveryFixture(t, "SINGLE", false, 1)
	var decision privateDeliveryDecision
	decodeDeliveryFixture(t, f.decisionRow, &decision)
	advance := func(p *privateDeliveryDecision) { p.Version++ }
	recipient := func(p *privateDeliveryDecision) { p.Recipient = privacy.NewCorrelation().ID() }
	channel := func(p *privateDeliveryDecision) { p.Channel = privacy.NewCorrelation().ID() }
	plan := func(p *privateDeliveryDecision) { p.Plan = privacy.NewCorrelation().ID() }
	for _, test := range []struct {
		name    string
		changes []func(*privateDeliveryDecision)
		allowed bool
	}{
		{name: "exact retry", allowed: true},
		{name: "same binding with newer decision", changes: []func(*privateDeliveryDecision){advance}},
		{name: "stale decision", changes: []func(*privateDeliveryDecision){func(p *privateDeliveryDecision) { p.Version-- }}},
		{name: "recipient", changes: []func(*privateDeliveryDecision){advance, recipient}},
		{name: "channel", changes: []func(*privateDeliveryDecision){advance, channel}},
		{name: "plan", changes: []func(*privateDeliveryDecision){advance, plan}},
		{name: "mode", changes: []func(*privateDeliveryDecision){advance, func(p *privateDeliveryDecision) { p.Mode = "PARTS" }}},
		{name: "downgrade", changes: []func(*privateDeliveryDecision){advance, func(p *privateDeliveryDecision) { p.Mode, p.Plan = "NONE", "" }}},
		{name: "new response with stale decision", changes: []func(*privateDeliveryDecision){func(p *privateDeliveryDecision) { p.ResponseVersion++ }, recipient}},
		{name: "new response and decision", changes: []func(*privateDeliveryDecision){func(p *privateDeliveryDecision) { p.ResponseVersion++ }, advance, recipient}, allowed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			changed := decision
			for _, change := range test.changes {
				change(&changed)
			}
			if changed.canBind(f.caseBinding) != test.allowed {
				t.Fatalf("expected binding allowed = %v", test.allowed)
			}
		})
	}
	legacy := maps.Clone(f.caseBinding)
	delete(legacy, "decisionResponseVersion")
	if decision.canBind(legacy) {
		t.Fatal("a binding without a response version cannot be replayed")
	}
}

func TestPrivateResolutionRequiresEvidenceAndBindingToken(t *testing.T) {
	for _, missing := range []string{"evidence", "decision token", "binding token"} {
		t.Run(missing, func(t *testing.T) {
			ctx := context.Background()
			f := newDeliveryFixture(t, "SINGLE", false, 1)
			row := producerCase(f)
			maps.Copy(row, f.caseBinding)
			f.rows[deliveryRowIndex(row)] = row
			var decision privateDeliveryDecision
			decodeDeliveryFixture(t, f.decisionRow, &decision)
			switch missing {
			case "evidence":
				decision.Evidence = nil
				delete(row, "decisionBindingToken")
			case "decision token":
				decision.Evidence.Token = ""
			case "binding token":
				delete(row, "decisionBindingToken")
			}
			f.rows[deliveryRowIndex(f.decisionRow)] = deliveryRow(t, f.decisionRow, decision)
			store, err := NewDynamoDBWithTransitionTime(testClient{
				get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
					return &dynamodb.GetItemOutput{Item: f.rows[deliveryRowIndex(in.Key)]}, nil
				},
				write: func(*dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
					t.Fatal("unconfirmed resolution attempted a write")
					return nil, nil
				},
			}, "test", func(context.Context) (time.Time, time.Time, error) { return f.now, f.now, nil })
			if err != nil {
				t.Fatal(err)
			}
			if err := store.ConsumePrivateResolution(ctx, f.current.ID, f.current.Version, decision.Version); err != privacy.Conflict {
				t.Fatalf("consumer accepted a resolution missing %s: %v", missing, err)
			}
			if err := store.ProducePrivateDeliveryDecision(ctx, f.current.ID, f.current.Version, decision.Version); err != privacy.Conflict {
				t.Fatalf("producer replay accepted a resolution missing %s: %v", missing, err)
			}
			coverage := coverageRevision{Revision: 10, ManifestVersion: 7, ResponseVersion: f.current.Version}
			if _, err := store.closeDeliveryConditions(ctx, f.pk, f.current, row, coverage); err != privacy.Conflict {
				t.Fatalf("CLOSE accepted a resolution missing %s: %v", missing, err)
			}
			if missing != "binding token" {
				f.rows[deliveryRowIndex(row)] = producerCase(f)
				if err := store.ConsumePrivateResolution(ctx, f.current.ID, f.current.Version, decision.Version); err != privacy.Conflict {
					t.Fatalf("consumer accepted an unbound decision missing %s: %v", missing, err)
				}
			}
		})
	}
}

type beforeDeliveryWrite struct {
	DynamoClient
	before func()
}

func (c beforeDeliveryWrite) TransactWriteItems(ctx context.Context, input *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	c.before()
	return c.DynamoClient.TransactWriteItems(ctx, input, options...)
}

func TestDynamoDBLocalCloseDelivery(t *testing.T) {
	endpoint := os.Getenv("DYNAMODB_LOCAL_ENDPOINT")
	if endpoint == "" {
		t.Skip("DYNAMODB_LOCAL_ENDPOINT is unset")
	}
	binary := filepath.Join(t.TempDir(), "private-resolution")
	if out, err := exec.Command("go", "build", "-o", binary, "../cmd/private-resolution").CombinedOutput(); err != nil {
		t.Fatalf("build private-resolution: %v\n%s", err, out)
	}
	ctx, client, table := localDynamoTable(t)
	runCommand := func(t *testing.T, endpoint, body string, wantExit int, wantOutput string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary)
		cmd.Env = []string{"DYNAMODB_LOCAL_ENDPOINT=" + endpoint, "PRIVACY_TABLE=" + table}
		cmd.Stdin = strings.NewReader(body)
		out, err := cmd.CombinedOutput()
		exit := 0
		if err != nil {
			var processErr *exec.ExitError
			if !errors.As(err, &processErr) {
				t.Fatal(err)
			}
			exit = processErr.ExitCode()
		}
		if exit != wantExit || string(out) != wantOutput {
			t.Fatalf("private-resolution exit %d, expected %d, generic output matched: %t", exit, wantExit, string(out) == wantOutput)
		}
	}
	for _, mode := range []string{"NONE", "NEUTRAL", "SINGLE", "PARTS", "MAX_PARTS"} {
		t.Run(mode, func(t *testing.T) {
			neutral := mode == "NEUTRAL"
			if neutral {
				mode = "NONE"
			}
			parts := 2
			if mode == "MAX_PARTS" {
				mode, parts = "PARTS", maxDeliveryParts
			}
			f := newDeliveryFixture(t, mode, neutral, parts)
			store, err := NewDynamoDBWithTransitionTime(client, table, func(context.Context) (time.Time, time.Time, error) {
				return f.now, f.now, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			put := func(row item) {
				t.Helper()
				if _, err := client.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: row}); err != nil {
					t.Fatal(err)
				}
			}
			remove := func(row item) {
				t.Helper()
				primary := key(text(row, "PK"), text(row, "SK"))
				if _, err := client.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: &table, Key: primary}); err != nil {
					t.Fatal(err)
				}
			}
			get := func(primary item) item {
				t.Helper()
				row, err := store.get(ctx, primary)
				if err != nil {
					t.Fatal(err)
				}
				return row
			}
			ref := func() privacy.Ref { return privacy.NewCorrelation().ID() }
			current := f.current
			caseKey := key(f.pk, "CASE")
			row := key(f.pk, "CASE")
			row["state"], row["version"] = stringValue(string(current.State)), number(current.Version)
			row["decision"], row["right"], row["assignedTo"] = stringValue(string(current.Decision)), stringValue(string(current.Right)), stringValue(string(current.AssignedTo))
			row["receivedAt"], row["updatedAt"] = timestamp(current.ReceivedAt), timestamp(current.UpdatedAt)
			row["subject"], row["trip"] = stringValue(string(current.Scope.Subject)), stringValue(string(current.Scope.Trip))
			put(row)
			permission := transitionPermissionKey(current.AssignedTo, domain.Close)
			permission["version"] = number(1)
			put(permission)
			var decision privateDeliveryDecision
			decodeDeliveryFixture(t, f.decisionRow, &decision)
			bindingProof := deliveryRowIndex(decision.confirmationKey(f.pk, "BINDING"))
			delete(f.rows, bindingProof)
			for _, private := range f.rows {
				put(private)
			}
			bind := func(store *DynamoDB) error {
				return store.ConsumePrivateResolution(ctx, current.ID, current.Version, decision.Version)
			}
			notification := func(responseVersion, decisionVersion uint64) string {
				return fmt.Sprintf(`{"requestId":%q,"responseVersion":%d,"decisionVersion":%d}`, current.ID, responseVersion, decisionVersion)
			}
			unbound := maps.Clone(row)
			if mode == "SINGLE" {
				runCommand(t, endpoint, notification(current.Version-1, decision.Version), 3, "resolution conflict\n")
				runCommand(t, endpoint, strings.TrimSuffix(notification(current.Version, decision.Version), "}")+`,"recipient":"synthetic"}`, 2, "invalid notification\n")
			}
			if mode == "SINGLE" {
				t.Run("private decision read unavailable", func(t *testing.T) {
					target, err := url.Parse(endpoint)
					if err != nil {
						t.Fatal("invalid local DynamoDB endpoint")
					}
					proxy := httputil.NewSingleHostReverseProxy(target)
					transport := &http.Transport{}
					defer transport.CloseIdleConnections()
					proxy.Transport = transport
					var failedReads atomic.Int32
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Header.Get("X-Amz-Target") == "DynamoDB_20120810.GetItem" {
							body, err := io.ReadAll(r.Body)
							if err != nil {
								http.Error(w, "fixture read failed", http.StatusBadRequest)
								return
							}
							var request struct {
								Key map[string]struct {
									Value string `json:"S"`
								}
							}
							if err := json.Unmarshal(body, &request); err != nil {
								http.Error(w, "fixture decode failed", http.StatusBadRequest)
								return
							}
							if request.Key["PK"].Value == f.pk && request.Key["SK"].Value == text(f.decisionRow, "SK") {
								failedReads.Add(1)
								w.Header().Set("Content-Type", "application/x-amz-json-1.0")
								w.WriteHeader(http.StatusBadRequest)
								_, _ = io.WriteString(w, `{"__type":"AccessDeniedException","message":"synthetic-private-read-failure"}`)
								return
							}
							r.Body = io.NopCloser(strings.NewReader(string(body)))
						}
						proxy.ServeHTTP(w, r)
					}))
					defer server.Close()

					runCommand(t, server.URL, notification(current.Version, decision.Version), 4, "resolution unavailable\n")
					if failedReads.Load() == 0 {
						t.Fatal("executable did not reach the private decision GetItem failure")
					}
					if !reflect.DeepEqual(get(caseKey), unbound) {
						t.Fatal("failed private decision read changed CASE")
					}
				})
			}
			for _, versions := range [][2]uint64{
				{current.Version - 1, decision.Version},
				{current.Version, decision.Version - 1},
			} {
				if err := store.ConsumePrivateResolution(ctx, current.ID, versions[0], versions[1]); err != privacy.Conflict {
					t.Fatalf("consumer accepted a stale notification: %v", err)
				}
			}
			if !reflect.DeepEqual(get(caseKey), unbound) ||
				!reflect.DeepEqual(get(deliveryDecisionKey(f.pk)), f.decisionRow) {
				t.Fatal("stale notifications changed durable state")
			}
			assertWriterRace := func(replace, restore item) {
				t.Helper()
				racing := *store
				racing.client = beforeDeliveryWrite{DynamoClient: client, before: func() { put(replace) }}
				if err := bind(&racing); err != privacy.Conflict {
					t.Fatalf("writer accepted a concurrent replacement: %v", err)
				}
				expected := unbound
				if text(replace, "SK") == "CASE" {
					expected = replace
				}
				if !reflect.DeepEqual(get(caseKey), expected) {
					t.Fatal("rejected writer changed CASE")
				}
				put(restore)
			}
			replacement := decision
			replacement.Version++
			assertWriterRace(deliveryRow(t, f.decisionRow, replacement), f.decisionRow)
			changedCase := maps.Clone(row)
			changedCase["version"] = number(current.Version + 1)
			assertWriterRace(changedCase, row)
			// Confirm the real writer persists only the binding and allows exact retries.
			maps.Copy(row, f.caseBinding)
			if mode == "SINGLE" {
				runCommand(t, endpoint, notification(current.Version, decision.Version), 4, "resolution unavailable\n")
				if !reflect.DeepEqual(get(caseKey), unbound) {
					t.Fatal("executable without a trusted time source changed CASE")
				}
			}
			for range 2 {
				if err := bind(store); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(get(caseKey), row) {
					t.Fatal("binding or retry changed unexpected CASE fields")
				}
			}

			f.rows[bindingProof] = get(decision.confirmationKey(f.pk, "BINDING"))

			const manifestVersion = 7
			inventory := domain.ApprovedInventory{RequestID: current.ID, Right: current.Right, Version: 1}
			for _, category := range domain.CoverageCatalog() {
				inventory.Copies = append(inventory.Copies, domain.InventoryCopy{Key: ref(), Category: category, Version: 1})
			}
			revision, err := store.PublishCoverageManifest(ctx, 0, manifestVersion, inventory)
			if err != nil {
				t.Fatal(err)
			}
			manifest, err := domain.BuildCoverageManifest(current.ID, current.Right, manifestVersion, inventory)
			if err != nil {
				t.Fatal(err)
			}
			byOwner := make(map[string][]domain.CoverageResult)
			for _, binding := range manifest.ExpectedCopies(current.Version) {
				evidence := domain.CoverageEvidence{Ref: ref(), Binding: binding, Status: domain.CoverageApplied}
				owner := binding.Copy.Category.Owner
				byOwner[owner] = append(byOwner[owner], domain.CoverageResult{
					Binding: binding, Status: evidence.Status, EvidenceRef: evidence.Ref, Evidence: evidence,
				})
			}
			input := domain.TransitionInput{Type: domain.Close, ExpectedVersion: current.Version}
			prepare := func() (eligibleDelivery, error) {
				return store.prepareClose(ctx, current.ID, current.AssignedTo, input)
			}
			if _, err := prepare(); err != privacy.Conflict {
				t.Fatalf("delivery credited without reconciled coverage: %v", err)
			}
			for owner, results := range byOwner {
				revision, err = store.RecordCoverageResults(ctx, current.ID, revision, manifestVersion, current.Version, owner, results)
				if err != nil {
					t.Fatal(err)
				}
			}
			var cert deliveryCertification
			if f.cert != nil {
				decodeDeliveryFixture(t, f.cert, &cert)
				cert.CoverageRevision = revision
				f.cert = deliveryRow(t, f.cert, cert)
				f.rows[deliveryRowIndex(f.cert)] = f.cert
				put(f.cert)
			}

			op, correlation := ref(), privacy.NewCorrelation()
			assertUnchanged := func(t *testing.T) {
				t.Helper()
				if !reflect.DeepEqual(get(caseKey), row) ||
					len(get(key(f.pk, "TRANSITION_RESULT#6"))) != 0 {
					t.Fatal("CLOSE changed durable state")
				}
				outbox, err := client.Query(ctx, &dynamodb.QueryInput{
					TableName: &table, ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("PK = :pk"),
					ExpressionAttributeValues: item{":pk": stringValue("OUTBOX#PRIVACY")},
				})
				if err != nil || len(outbox.Items) != 0 {
					t.Fatalf("CLOSE populated the outbox: %v", err)
				}
			}
			assertBlocked := func() {
				t.Helper()
				view, err := store.ApplyTransition(ctx, current.ID, current.AssignedTo, op, input, correlation)
				if err != privacy.Conflict || view != (domain.RequestView{}) {
					t.Fatalf("CLOSE returned a view or unexpected error: %v", err)
				}
				assertUnchanged(t)
			}
			next := current
			next.State, next.Version, next.UpdatedAt = privacy.Closed, current.Version+1, f.now
			commitClose := func(eligible eligibleDelivery) error {
				actions := append(append([]types.TransactWriteItem{}, eligible.guards...), store.updateCase(eligible.caseCondition, next))
				_, err := client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: actions})
				return err
			}
			assertStaleGuard := func(eligible eligibleDelivery, target item) {
				t.Helper()
				var canceled *types.TransactionCanceledException
				before := get(caseKey)
				err := commitClose(eligible)
				if !errors.As(err, &canceled) || len(canceled.CancellationReasons) != len(eligible.guards)+1 {
					t.Fatalf("stale preflight did not fence transaction: %v", err)
				}
				if !reflect.DeepEqual(get(caseKey), before) {
					t.Fatal("canceled transaction changed the case")
				}
				index := len(eligible.guards)
				if text(target, "SK") != "CASE" {
					index = -1
					for i, action := range eligible.guards {
						if deliveryRowIndex(action.ConditionCheck.Key) == deliveryRowIndex(target) {
							index = i
							break
						}
					}
				}
				if index < 0 || aws.ToString(canceled.CancellationReasons[index].Code) != "ConditionalCheckFailed" {
					t.Fatal("expected the replaced row to fail its predicate")
				}
			}
			t.Run("HTTP CLOSE", func(t *testing.T) {
				body, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				samples := 0
				clockErr := errors.New("synthetic clock failure")
				httpStore, err := NewDynamoDBWithTransitionTime(client, table, func(context.Context) (time.Time, time.Time, error) {
					// CLOSE samples time after validating coverage and delivery evidence.
					samples++
					return f.now, f.now, clockErr
				})
				if err != nil {
					t.Fatal(err)
				}
				handler := requesthttp.NewTransitionHandler(httpStore.ApplyTransition)
				post := func(code privacy.Code, wantSamples int) {
					t.Helper()
					samples = 0
					req := httptest.NewRequestWithContext(requesthttp.WithTransitionAttempt(ctx, current.AssignedTo, op),
						http.MethodPost, "/", strings.NewReader(string(body)))
					req.SetPathValue("id", string(current.ID))
					req.Header.Set("Content-Type", "application/json")
					response := httptest.NewRecorder()
					handler.ServeHTTP(response, req)
					assertPrivacyHTTPError(t, response, code)
					if samples != wantSamples {
						t.Fatalf("expected %d delivery time samples during CLOSE, got %d", wantSamples, samples)
					}
					assertUnchanged(t)
				}
				post(privacy.Unavailable, 1)
				clockErr = nil
				post(privacy.Conflict, 1)
				if mode == "NONE" {
					var accepted ackAccepted
					decodeDeliveryFixture(t, f.ackAcceptance, &accepted)
					put(deliveryRow(t, f.ackControl, accepted.Decision))
					post(privacy.Conflict, 0)
					put(f.ackControl)
				}
			})
			eligible, err := prepare()
			if err != nil {
				t.Fatal(err)
			}
			if err := commitClose(eligible); err != nil {
				t.Fatal(err)
			}
			if closed := decodeCase(current.ID, get(caseKey)); closed.State != next.State || closed.Version != next.Version {
				t.Fatalf("conditional CASE update did not persist state and version")
			}
			assertStaleGuard(eligible, row)
			put(row)
			if mode == "NONE" {
				var accepted ackAccepted
				decodeDeliveryFixture(t, f.ackAcceptance, &accepted)
				put(deliveryRow(t, f.ackControl, accepted.Decision))
				assertStaleGuard(eligible, f.ackControl)
				assertBlocked()
				put(f.ackControl)

				for _, target := range []item{f.ackControl, f.ackAcceptance} {
					remove(target)
					assertStaleGuard(eligible, target)
					assertBlocked()
					put(target)
				}
				accepted.Decision.ResponseHash = strings.Repeat("0", 64)
				put(deliveryRow(t, f.ackAcceptance, accepted))
				assertStaleGuard(eligible, f.ackAcceptance)
				assertBlocked()
				put(f.ackAcceptance)

				revoked := maps.Clone(f.authority)
				revoked["ackRevocation"] = stringValue("REVOCATION_REQUESTED")
				put(revoked)
				assertStaleGuard(eligible, f.authority)
				assertBlocked()
				put(f.authority)
			}

			for _, field := range []string{"decisionVersion", "decisionResponseVersion", "decisionDeliveryMode", "decisionDeliveryPlan", "decisionDeliveryRecipient", "decisionDeliveryChannel"} {
				changed := maps.Clone(row)
				delete(changed, field)
				put(changed)
				assertStaleGuard(eligible, row)
				if _, err := prepare(); err != privacy.Conflict {
					t.Fatalf("missing decision field %s accepted: %v", field, err)
				}
				put(row)
			}

			assertBindingRejected := func(changed privateDeliveryDecision) {
				t.Helper()
				changedRow := deliveryRow(t, f.decisionRow, changed)
				put(changedRow)
				if mode == "SINGLE" && changed.Recipient != decision.Recipient {
					runCommand(t, endpoint, notification(current.Version, changed.Version), 3, "resolution conflict\n")
				}
				if err := store.ConsumePrivateResolution(ctx, current.ID, current.Version, changed.Version); err != privacy.Conflict {
					t.Fatalf("writer accepted a substituted binding: %v", err)
				}
				if !reflect.DeepEqual(get(caseKey), row) ||
					!reflect.DeepEqual(get(deliveryDecisionKey(f.pk)), changedRow) {
					t.Fatal("rejected binding changed durable state")
				}
				assertBlocked()
				put(f.decisionRow)
			}
			if f.manifest != nil {
				for _, substitute := range []func(*privateDeliveryDecision){
					func(p *privateDeliveryDecision) { p.Plan = ref() },
					func(p *privateDeliveryDecision) {
						p.Mode = "SINGLE"
						if decision.Mode == "SINGLE" {
							p.Mode = "PARTS"
						}
					},
					func(p *privateDeliveryDecision) { p.Mode, p.Plan = "NONE", "" },
				} {
					changed := decision
					changed.Version++
					substitute(&changed)
					if !changed.validFor(current) {
						t.Fatal("substitution must be independently valid for CASE")
					}
					assertBindingRejected(changed)
				}
			}

			for _, original := range []privacy.Ref{decision.Recipient, decision.Channel} {
				alternate := ref()
				var alternateKeys []item
				for _, private := range f.rows {
					if text(private, "SK") == "PRIVATE_DELIVERY_DECISION" {
						continue
					}
					changed := maps.Clone(private)
					for _, field := range []string{"PK", "SK", "payload"} {
						changed[field] = stringValue(strings.ReplaceAll(text(private, field), string(original), string(alternate)))
					}
					put(changed)
					if deliveryRowIndex(changed) != deliveryRowIndex(private) {
						alternateKeys = append(alternateKeys, changed)
					}
				}
				if original == decision.Recipient && !neutral {
					var delivery privateDelivery
					decodeDeliveryFixture(t, f.delivery, &delivery)
					var identity deliveryIdentity
					decodeDeliveryFixture(t, f.active, &identity)
					for _, recipient := range []privacy.Ref{original, alternate} {
						delivery.Recipient = recipient
						reader := deliveryGuardReader{store: store}
						from, until, err := reader.authority(ctx, f.pk, delivery, identity)
						if err != nil || f.now.Before(from) || !f.now.Before(until) {
							t.Fatalf("expected independently current authority for the same subject, trip and right: %v", err)
						}
					}
				}
				if _, err := prepare(); err != privacy.Conflict {
					t.Fatalf("coherent evidence for an alternate destination was accepted: %v", err)
				}
				assertBlocked()
				for _, private := range f.rows {
					put(private)
				}
				for _, alternateKey := range alternateKeys {
					remove(alternateKey)
				}
				changed := decision
				if original == decision.Recipient {
					changed.Recipient = alternate
				} else {
					changed.Channel = alternate
				}
				put(deliveryRow(t, f.decisionRow, changed))
				assertStaleGuard(eligible, f.decisionRow)
				assertBindingRejected(changed)
				changed.Version++
				assertBindingRejected(changed)
			}

			// Replace a checked row after preflight and before the transaction,
			// then require the exact stale predicate to cancel the write.
			for _, target := range []item{f.active, f.link, f.ack, f.ackAuth, f.authority, f.receipt, f.cert, f.manifest} {
				if target == nil {
					continue
				}
				stale := key(text(target, "PK"), text(target, "SK"))
				stale["payload"] = stringValue(text(target, "payload") + " null")
				put(stale)
				assertStaleGuard(eligible, target)
				if _, err := prepare(); err != privacy.Conflict {
					t.Fatalf("expected corrupt record to reject eligibility: %v", err)
				}
				assertBlocked()
				put(target)
			}
			if f.manifest != nil {
				var downgraded privateDelivery
				var ack deliveryAcknowledgement
				var receipt deliveryServiceReceipt
				decodeDeliveryFixture(t, f.delivery, &downgraded)
				decodeDeliveryFixture(t, f.ack, &ack)
				responseKey := key(f.pk, "DELIVERY_RESPONSE")
				receiptKey := key(f.pk, "DELIVERY_SERVICE#"+string(downgraded.DeliveryID)+"#0")
				originalResponse, originalReceipt := get(responseKey), get(receiptKey)
				decodeDeliveryFixture(t, originalReceipt, &receipt)
				downgraded.Mode, downgraded.Plan, downgraded.ExportID = "NONE", "", ""
				downgraded.ManifestVersion, downgraded.Ordinals = 0, []uint64{}
				ack.privateDelivery, ack.ServiceReceipts = downgraded, ack.ServiceReceipts[:1]
				receipt.ExportID, receipt.ManifestVersion = "", 0
				put(deliveryRow(t, responseKey, downgraded.deliveryResponse))
				put(deliveryRow(t, f.delivery, downgraded))
				put(deliveryRow(t, f.ack, ack))
				put(deliveryRow(t, receiptKey, receipt))
				if _, err := prepare(); err != privacy.Conflict {
					t.Fatalf("exportable decision accepted matching NONE evidence: %v", err)
				}
				assertStaleGuard(eligible, responseKey)
				assertBlocked()

				for _, original := range []item{originalResponse, originalReceipt, f.delivery, f.ack} {
					put(original)
				}
				changedPlan := maps.Clone(row)
				changedPlan["decisionDeliveryPlan"] = stringValue(string(ref()))
				put(changedPlan)
				assertStaleGuard(eligible, row)
				if _, err := prepare(); err != privacy.Conflict {
					t.Fatalf("delivery accepted for a different decision plan: %v", err)
				}
				put(row)
			}
			if mode == "PARTS" {
				var delivery privateDelivery
				var ack deliveryAcknowledgement
				decodeDeliveryFixture(t, f.delivery, &delivery)
				decodeDeliveryFixture(t, f.ack, &ack)
				delivery.Ordinals, cert.Ordinals, ack.Ordinals = []uint64{1}, []uint64{1}, []uint64{1}
				cert.Objects, ack.ServiceReceipts = cert.Objects[:1], ack.ServiceReceipts[:2]
				put(deliveryRow(t, f.delivery, delivery))
				put(deliveryRow(t, f.cert, cert))
				put(deliveryRow(t, f.ack, ack))
				remove(f.receipt)
				if _, err := prepare(); err != privacy.Conflict {
					t.Fatalf("truncated delivery passed the independent manifest: %v", err)
				}
				assertBlocked()
				for _, original := range []item{f.delivery, f.cert, f.ack, f.receipt} {
					put(original)
				}
			}
			if f.manifest != nil {
				for _, target := range []item{f.manifest, f.cert, f.receipt} {
					for _, changed := range changedDeliveryIntegrity(t, target) {
						put(changed)
						if _, err := prepare(); err != privacy.Conflict {
							t.Fatalf("changed object metadata still eligible: %v", err)
						}
						assertStaleGuard(eligible, target)
						assertBlocked()
						put(target)
					}
				}
				for _, change := range []func(*activeExportManifest){
					func(m *activeExportManifest) { m.RequestID = ref() },
					func(m *activeExportManifest) { m.ManifestVersion-- },
					func(m *activeExportManifest) { m.ExpiresAt = f.now },
					func(m *activeExportManifest) { m.PartCount = maxDeliveryParts + 1 },
					func(m *activeExportManifest) { m.Objects[0].ObjectID = ref() },
					func(m *activeExportManifest) { m.Objects[0].ReceiptID = ref() },
				} {
					var manifest activeExportManifest
					decodeDeliveryFixture(t, f.manifest, &manifest)
					change(&manifest)
					put(deliveryRow(t, f.manifest, manifest))
					if _, err := prepare(); err != privacy.Conflict {
						t.Fatalf("invalid active manifest accepted: %v", err)
					}
					assertBlocked()
				}
				put(f.manifest)
				owner := inventory.Copies[0].Category.Owner
				results := byOwner[owner]
				results[0].EvidenceRef = ref()
				results[0].Evidence.Ref = results[0].EvidenceRef
				revision, err = store.RecordCoverageResults(ctx, current.ID, revision, manifestVersion, current.Version, owner, results)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := store.closeCoverageConditions(ctx, f.pk, current); err != nil {
					t.Fatalf("coverage replacement must stay reconciled: %v", err)
				}
				if _, err := prepare(); err != privacy.Conflict || commitClose(eligible) == nil {
					t.Fatalf("coverage replacement did not invalidate certification and CAS: %v", err)
				}
				assertBlocked()
				decodeDeliveryFixture(t, f.cert, &cert)
				cert.CoverageRevision = revision
				put(deliveryRow(t, f.cert, cert))
				eligible, err = prepare()
				if err != nil {
					t.Fatal(err)
				}
			}
			remove(f.receipt)
			if _, err := prepare(); err != privacy.Conflict || commitClose(eligible) == nil {
				t.Fatalf("deleted service receipt did not fence CLOSE: %v", err)
			}
			assertBlocked()
		})
	}
}

// Replace one field in the last attachment without changing any references or
// ordinals. Also exercise records written without integrity metadata.
func changedDeliveryIntegrity(t *testing.T, row item) []item {
	t.Helper()
	var changed []item
	for _, mutate := range []func(*deliveryObjectIntegrity){
		func(o *deliveryObjectIntegrity) { o.ObjectVersion = "different-storage-version" },
		func(o *deliveryObjectIntegrity) { o.ObjectVersion = `<&>"\` },
		func(o *deliveryObjectIntegrity) { o.SizeBytes++ },
		func(o *deliveryObjectIntegrity) { o.SHA256 = strings.Repeat("cd", 32) },
		func(o *deliveryObjectIntegrity) { *o = deliveryObjectIntegrity{} },
	} {
		switch sk := text(row, "SK"); {
		case strings.HasPrefix(sk, "DELIVERY_EXPORT_MANIFEST#"):
			var manifest activeExportManifest
			decodeDeliveryFixture(t, row, &manifest)
			mutate(&manifest.Objects[len(manifest.Objects)-1].deliveryObjectIntegrity)
			changed = append(changed, deliveryRow(t, row, manifest))
		case strings.HasPrefix(sk, "DELIVERY_CERTIFICATION#"):
			var cert deliveryCertification
			decodeDeliveryFixture(t, row, &cert)
			mutate(&cert.Objects[len(cert.Objects)-1].deliveryObjectIntegrity)
			changed = append(changed, deliveryRow(t, row, cert))
		default:
			var receipt deliveryServiceReceipt
			decodeDeliveryFixture(t, row, &receipt)
			mutate(&receipt.deliveryObjectIntegrity)
			changed = append(changed, deliveryRow(t, row, receipt))
		}
	}
	return changed
}

func decodeDeliveryFixture(t *testing.T, row item, target any) {
	t.Helper()
	if err := json.Unmarshal([]byte(text(row, "payload")), target); err != nil {
		t.Fatal(err)
	}
}
