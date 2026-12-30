package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/ackruntime"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
)

func TestDynamoDBLocalAckSharedSendSlot(t *testing.T) {
	ctx, client, table := localDynamoTable(t)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	f := newDeliveryFixture(t, "NONE", false, 0)
	var arrived atomic.Int32
	barrier := make(chan struct{})
	fault := &ackPostFaultClient{Client: client}
	fault.commit = func(ctx context.Context, in *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
		for _, action := range in.TransactItems {
			if action.Update == nil || *action.Update.UpdateExpression != "SET ackSendSlot = :slot" {
				continue
			}
			if arrived.Add(1) == 2 {
				close(barrier)
			}
			select {
			case <-barrier:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			break
		}
		return client.TransactWriteItems(ctx, in, options...)
	}
	store, err := NewDynamoDBWithTransitionTime(fault, table, func(context.Context) (time.Time, time.Time, error) {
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
	record, ok := decodeAuthority(text(f.authority, "payload"))
	if !ok {
		t.Fatal("autoridad de prueba inválida")
	}
	authority := key(text(f.authority, "PK"), text(f.authority, "SK"))
	put(f.authority)
	ref := func() privacy.Ref { return privacy.NewCorrelation().ID() }
	ids := []privacy.Ref{ref(), ref()}
	var next atomic.Int32
	var posts [2]atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/invocation/next") {
			w.Header().Set("Lambda-Runtime-Aws-Request-Id", string(ids[next.Add(1)-1]))
			return
		}
		for index, id := range ids {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/invocation/"+string(id)+"/response") {
				posts[index].Add(1)
				w.WriteHeader(http.StatusAccepted)
				return
			}
		}
		t.Error("llamada inesperada al Runtime")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	api, err := ackruntime.New(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	prepare := func() *AckPostCapability {
		t.Helper()
		// Los dos intentos parten de reservas POSTING distintas y usan la
		// misma cabecera de autoridad. Cada sesión tiene su propio slot.
		id := deliveryIdentity{RequestID: ref(), DeliveryID: ref(), Recipient: record.Actor, Generation: 1, ResponseVersion: 1}
		pk := "REQUEST#" + string(id.RequestID)
		response, inv, err := api.Next(ctx)
		if err != nil || inv.ID() == "" {
			t.Fatalf("invocación inválida: %v", err)
		}
		_ = response.Body.Close()
		channel, runtimeID := ref(), privacy.Ref(inv.ID())
		session := ackPostSession{ID: ref(), Actor: record.Actor, Channel: channel, Version: 1,
			Permission: "ACK_DELIVERY", ValidFrom: record.ValidFrom, ExpiresAt: record.ExpiresAt}
		sessionKey := key("DELIVERY_SESSION", string(session.ID))
		sessionRow := deliveryRow(t, sessionKey, session)
		put(sessionRow)
		correlation := privacy.NewCorrelation()
		body, err := requesthttp.EncodeAckCreated(f.now, correlation)
		if err != nil {
			t.Fatal(err)
		}
		posting := ackPosting{ackPostOwner: ackPostOwner{
			deliveryIdentity: id, Session: session.ID, Channel: channel,
			Fence: ref(), Invocation: ref(), Operation: "ACK_DELIVERY",
			State: "POSTING", ControlNumber: 1, RuntimeInvocation: runtimeID,
		}, Reservation: ref(), Correlation: correlation.ID(), ResponseHash: ackPostHash(body)}
		control := ackPostControlKey(pk, id)
		reservation := key(pk, "DELIVERY_ACK_POST#"+string(runtimeID))
		put(deliveryRow(t, control, posting))
		put(deliveryRow(t, reservation, posting))
		resultKey := key(pk, "DELIVERY_ACK_RESULT#"+ackPostGeneration(id))
		result := deliveryRow(t, resultKey, ackPostResult{deliveryIdentity: id})
		put(result)
		return &AckPostCapability{state: &ackSend{
			store: store, invocation: inv, posting: posting, raw: ackJSON(posting), envelope: body, correlation: correlation,
			control: control, reservation: reservation, authority: authority,
			delivery: privateDelivery{deliveryResponse: deliveryResponse{Subject: record.Scope.Subject,
				Trip: record.Scope.Trip, Right: privacy.Access, AuthorityVersion: record.Version}},
			authorityFrom: record.ValidFrom, authorityUntil: record.ExpiresAt, budget: 400 * time.Millisecond,
			guards: []types.TransactWriteItem{
				store.transitionGuard(sessionKey, "payload", sessionRow["payload"]),
				store.transitionGuard(authority, "payload", f.authority["payload"]),
			},
			resultGuard: store.transitionGuard(resultKey, "payload", result["payload"]),
		}}
	}
	first, second := prepare(), prepare()
	type result struct {
		capability *AckPostCapability
		output     AckAuthorizedOutput
		err        error
	}
	results := make(chan result, 2)
	for _, capability := range []*AckPostCapability{first, second} {
		go func() {
			output, err := capability.Authorize(ctx, capability.state.invocation, sha256.Sum256(capability.Envelope()))
			results <- result{capability, output, err}
		}()
	}
	var created, conflicted *AckPostCapability
	for range 2 {
		got := <-results
		var envelope struct{ StatusCode int }
		if got.err != nil || json.Unmarshal(got.output.Envelope, &envelope) != nil {
			t.Errorf("autorización sin sobre HTTP: %v", got.err)
			continue
		}
		switch envelope.StatusCode {
		case http.StatusCreated:
			created = got.capability
		case http.StatusConflict:
			conflicted = got.capability
		default:
			t.Errorf("status inesperado: %d", envelope.StatusCode)
			continue
		}
		inv := got.capability.state.invocation
		if _, err := api.Respond(ctx, got.output.Output, inv, got.output.Envelope); err != nil {
			t.Errorf("Runtime rechazó el sobre: %v", err)
		}
		if _, err := api.Respond(ctx, got.output.Output, inv, got.output.Envelope); err == nil {
			t.Error("el Runtime permitió un segundo envío")
		}
	}
	if created == nil || conflicted == nil || arrived.Load() < 2 || posts[0].Load() != 1 || posts[1].Load() != 1 {
		t.Fatal("se esperaba un solo ganador y un 409, con un POST por invocación")
	}
	firstSlot, err := store.get(ctx, authority)
	var decision ackSendDecision
	if err != nil || !decodeDeliveryPayload(text(firstSlot, "ackSendSlot"), maxDeliveryPayload, &decision) ||
		decision.Posting.RuntimeInvocation != created.state.posting.RuntimeInvocation {
		t.Fatal("el segundo intento cambió el slot compartido")
	}
	secondSession, err := store.get(ctx, key("DELIVERY_SESSION", string(conflicted.state.posting.Session)))
	if err != nil || secondSession["ackSendSlot"] != nil {
		t.Fatal("el permiso denegado ocupó el slot de sesión")
	}
}

func TestAckWriteDistinguishesCancellationFromLostResponse(t *testing.T) {
	lost := errors.New("synthetic lost response")
	conflict := "TransactionConflict"
	conditional := "ConditionalCheckFailed"
	for _, tc := range []struct {
		name    string
		failure error
		want    error
	}{
		{"cancelled by contention", &types.TransactionCanceledException{
			CancellationReasons: []types.CancellationReason{{}, {Code: &conflict}},
		}, errAckWriteConflict},
		{"cancelled by condition", &types.TransactionCanceledException{
			CancellationReasons: []types.CancellationReason{{Code: &conditional}},
		}, errAckPostCondition},
		{"lost response", lost, lost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &ackPostFaultClient{commit: func(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
				return nil, tc.failure
			}}
			store := &DynamoDB{client: client}
			if err := store.ackWrite(context.Background(), nil); !errors.Is(err, tc.want) {
				t.Fatalf("esperaba %v, obtuvo %v", tc.want, err)
			}
		})
	}
}

func TestAckPreparationRequiresRuntimeInvocation(t *testing.T) {
	var store *DynamoDB
	ingress := requesthttp.AckIngress{Invocation: privacy.NewCorrelation().ID()}
	capability, err := store.PrepareAckPost(context.Background(), privacy.NewCorrelation().ID(), ackruntime.Invocation{}, ingress,
		"opaque-ack-key", requesthttp.AckCommand{}, privacy.NewCorrelation())
	if capability != nil || err != privacy.Unauthorized {
		t.Fatal("la atestación suplió el identificador ausente de Runtime API")
	}
}

func TestAckDenialSessionPrecedence(t *testing.T) {
	now := time.Date(2026, 1, 1, 1, 30, 0, 0, time.UTC)
	identity := deliveryIdentity{RequestID: "request", Recipient: "actor", Generation: 2}
	send := ackSend{
		posting: ackPosting{ackPostOwner: ackPostOwner{deliveryIdentity: identity, Session: "session", Channel: "channel"}},
		store:   &DynamoDB{transitionTime: func(context.Context) (time.Time, time.Time, error) { return now, now, nil }},
	}
	valid := ackPostSession{ID: "session", Actor: "actor", Channel: "channel", Version: 1, Permission: "ACK_DELIVERY",
		ValidFrom: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour)}
	for _, tc := range []struct {
		name string
		edit func(*ackPostSession)
		want privacy.Code
	}{
		{"expired before permission", func(s *ackPostSession) { s.ExpiresAt, s.Permission = now, "" }, privacy.TokenExpired},
		{"missing session version", func(s *ackPostSession) { s.Version = 0 }, privacy.Unauthorized},
		{"future session", func(s *ackPostSession) { s.ValidFrom = now.Add(time.Minute) }, privacy.Unauthorized},
		{"missing permission before authority", func(s *ackPostSession) { s.Permission = "" }, privacy.Forbidden},
		{"stale generation before authority", func(s *ackPostSession) {
			s.Binding = deliveryIdentity{RequestID: identity.RequestID, Generation: 1}
		}, privacy.Unauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := valid
			tc.edit(&session)
			if _, _, got := send.sessionDenial(context.Background(), item{"payload": stringValue(ackJSON(session))}); got != tc.want {
				t.Fatalf("esperaba %s, obtuvo %s", tc.want, got)
			}
		})
	}
}

func TestAckSuccessVigency(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		at, previous time.Time
		expiredGrant bool
		want         error
	}{
		{"valid", now, now, false, nil},
		{"session has not started", now.Add(-3 * time.Minute), now, false, privacy.Unauthorized},
		{"authority has not started", now.Add(-90 * time.Second), now, false, privacy.NotFound},
		{"clock regressed within both windows", now.Add(-time.Second), now, false, privacy.Unavailable},
		{"session expired", now.Add(2 * time.Hour), now, false, privacy.TokenExpired},
		{"grant expired", now.Add(time.Minute), now, true, privacy.Unauthorized},
		{"authority and grant expired", now.Add(time.Hour), now, true, privacy.NotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			s := ackSend{
				store: &DynamoDB{transitionTime: func(context.Context) (time.Time, time.Time, error) {
					return tc.at, tc.at, nil
				}},
				sessionFrom: now.Add(-2 * time.Minute), sessionUntil: now.Add(2 * time.Hour),
				authorityFrom: now.Add(-time.Minute), authorityUntil: now.Add(time.Hour),
				lastSample:   transitionTimeSample{earliest: tc.previous, latest: tc.previous},
				sendDeadline: time.Now().Add(8 * time.Second), budget: time.Second,
			}
			if tc.expiredGrant {
				s.grantGuard = &types.ConditionCheck{}
				s.grantUntil = tc.at
			}
			if _, err := s.vigencyDeadline(ctx); !errors.Is(err, tc.want) {
				t.Fatalf("guarda de permiso: esperaba %v, obtuvo %v", tc.want, err)
			}
			if _, err := s.transportDeadline(ctx); !errors.Is(err, tc.want) {
				t.Fatalf("guarda de transporte: esperaba %v, obtuvo %v", tc.want, err)
			}
		})
	}
}
