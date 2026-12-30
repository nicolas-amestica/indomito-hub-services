package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/ackruntime"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
)

type ackPostFaultClient struct {
	*dynamodb.Client
	before     func()
	after      func()
	afterProof func()
	afterRead  func(item)
	loseReply  bool
	failProof  bool
	commit     func(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}

func (c *ackPostFaultClient) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if c.commit != nil {
		return c.commit(ctx, in, options...)
	}
	if c.before != nil {
		c.before()
	}
	out, err := c.Client.TransactWriteItems(ctx, in, options...)
	if err == nil && c.after != nil {
		c.after()
	}
	if err == nil && c.loseReply {
		return nil, errors.New("respuesta de DynamoDB perdida")
	}
	return out, err
}

func (c *ackPostFaultClient) TransactGetItems(ctx context.Context, in *dynamodb.TransactGetItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactGetItemsOutput, error) {
	if c.failProof {
		return nil, errors.New("comprobante sintético no disponible")
	}
	out, err := c.Client.TransactGetItems(ctx, in, options...)
	if err == nil && c.afterProof != nil {
		c.afterProof()
	}
	return out, err
}

func (c *ackPostFaultClient) GetItem(ctx context.Context, in *dynamodb.GetItemInput, options ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	out, err := c.Client.GetItem(ctx, in, options...)
	if err == nil && c.afterRead != nil {
		c.afterRead(in.Key)
	}
	return out, err
}

func TestDynamoDBLocalAckPostHTTP(t *testing.T) {
	var bootstrap string
	buildBootstrap := func() string {
		t.Helper()
		binary := filepath.Join(t.TempDir(), "ack-bootstrap.test")
		cmd := exec.Command("go", "test", "-c", "-o", binary, "../cmd/ack-bootstrap")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("compile runtime fixture: %v\n%s", err, output)
		}
		return binary
	}
	for _, name := range []string{
		"ordinary", "neutral",
		"ordinary/prepared/runtime-success", "neutral/prepared/runtime-success",
		"ordinary/prepared/runtime-gateway-success", "neutral/prepared/runtime-gateway-success",
		"ordinary/prepared/runtime-gateway-wrong-resource", "neutral/prepared/runtime-gateway-wrong-session",
		"ordinary/prepared/runtime-gateway-revoked-before-permit", "ordinary/prepared/runtime-gateway-revoke-last-window",
		"ordinary/prepared/runtime-gateway-disconnect",
		"ordinary/prepared/runtime-gateway-expiry-resolution", "neutral/prepared/runtime-gateway-expiry-resolution",
		"ordinary/prepared/runtime-gateway-expiry-acquire", "neutral/prepared/runtime-gateway-expiry-acquire",
		"ordinary/prepared/runtime-gateway-expiry-commit", "neutral/prepared/runtime-gateway-expiry-commit",
		"ordinary/prepared/runtime-gateway-authority-expiry-resolution", "neutral/prepared/runtime-gateway-authority-expiry-resolution",
		"ordinary/prepared/runtime-gateway-authority-expiry-reserve", "neutral/prepared/runtime-gateway-authority-expiry-reserve",
		"ordinary/prepared/runtime-gateway-authority-expiry-acquire", "neutral/prepared/runtime-gateway-authority-expiry-acquire",
		"ordinary/prepared/runtime-gateway-authority-expiry-reread", "neutral/prepared/runtime-gateway-authority-expiry-reread",
		"ordinary/prepared/runtime-gateway-authority-expiry-commit", "neutral/prepared/runtime-gateway-authority-expiry-commit",
		"ordinary/prepared/runtime-gateway-authority-expiry-after-permit", "neutral/prepared/runtime-gateway-authority-expiry-after-permit",
		"ordinary/prepared/runtime-gateway-expiry-after-permit", "neutral/prepared/runtime-gateway-expiry-after-permit",
		"ordinary/prepared/runtime-gateway-stale-generation",
		"ordinary/prepared/runtime-cas-lost", "neutral/prepared/runtime-cas-lost",
		"ordinary/prepared/runtime-cas-error", "neutral/prepared/runtime-cas-error",
		"ordinary/prepared/runtime-cas-absent", "neutral/prepared/runtime-cas-inconsistent",
		"ordinary/prepared/runtime-cas-inaccessible",
		"ordinary/prepared/runtime-disconnect", "neutral/prepared/runtime-disconnect",
		"ordinary/prepared/runtime-truncated", "neutral/prepared/runtime-truncated",
		"ordinary/prepared/runtime-revoked", "neutral/prepared/runtime-revoked",
		"ordinary/prepared/runtime-future-authority", "neutral/prepared/runtime-future-authority",
		"ordinary/prepared/runtime-expiry", "neutral/prepared/runtime-expiry",
		"ordinary/prepared/runtime-expiry-after-permit", "neutral/prepared/runtime-expiry-after-permit",
		"ordinary/prepared/runtime-revocation-pending", "neutral/prepared/runtime-revocation-pending",
		"ordinary/prepared/runtime-rollback-before-permit", "neutral/prepared/runtime-rollback-before-permit",
		"ordinary/prepared/runtime-rollback-after-permit", "neutral/prepared/runtime-rollback-after-permit",
		"ordinary/prepared/runtime-before-start-before-permit", "neutral/prepared/runtime-before-start-before-permit",
		"ordinary/prepared/runtime-before-start-after-permit", "neutral/prepared/runtime-before-start-after-permit",
		"ordinary/prepared/runtime-before-authority-before-permit", "neutral/prepared/runtime-before-authority-before-permit",
		"ordinary/prepared/runtime-before-authority-after-permit", "neutral/prepared/runtime-before-authority-after-permit",
		"ordinary/prepared/runtime-permit-conflict", "neutral/prepared/runtime-permit-conflict-revoked",
		"ordinary/prepared/runtime-permit-lost", "neutral/prepared/runtime-permit-lost",
		"ordinary/prepared/runtime-permit-lost-control", "neutral/prepared/runtime-permit-lost-receipt",
		"ordinary/prepared/runtime-permit-lost-session", "neutral/prepared/runtime-permit-lost-authority",
		"ordinary/prepared/race", "neutral/prepared/lost_acquire",
		"ordinary/prepared/lost_posting", "neutral/prepared/lost_final",
		"neutral/prepared/hash_pair",
		"ordinary/prepared/hash", "neutral/prepared/expired", "ordinary/prepared/revoked",
		"neutral/prepared/foreign", "ordinary/prepared/unproven",
		"ordinary/prepared/order", "neutral/prepared/final_revocation",
		"ordinary/prepared/auth_guard", "neutral/prepared/auth_guard",
		"ordinary/first_commit_in_flight/session", "ordinary/first_commit_in_flight/authority",
		"neutral/first_commit_in_flight/session", "neutral/first_commit_in_flight/authority",
	} {
		mode, scenario, lateFirst := strings.Cut(name, "/")
		_, expirySource, _ := strings.Cut(scenario, "/")
		t.Run(name, func(t *testing.T) {
			ctx, client, table := localDynamoTable(t)
			f := newDeliveryFixture(t, "NONE", mode == "neutral", 0)
			fault := &ackPostFaultClient{Client: client}
			now := f.now
			var step time.Duration
			var clockFailed bool
			store, err := NewDynamoDBWithTransitionTime(fault, table, func(context.Context) (time.Time, time.Time, error) {
				if clockFailed {
					return time.Time{}, time.Time{}, errors.New("reloj sintético no disponible")
				}
				sample := now
				if step != 0 {
					now = now.Add(step)
				}
				return sample, sample, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			put := func(t *testing.T, row item) {
				t.Helper()
				if _, err := client.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: row}); err != nil {
					t.Fatal(err)
				}
			}
			for name, row := range f.rows {
				if name != deliveryRowIndex(f.ack) && name != deliveryRowIndex(f.link) &&
					name != deliveryRowIndex(f.ackControl) && name != deliveryRowIndex(f.ackAcceptance) {
					put(t, row)
				}
			}
			current := f.current
			caseRow := key(f.pk, "CASE")
			maps.Copy(caseRow, f.caseBinding)
			caseRow["state"], caseRow["version"] = stringValue(string(current.State)), number(current.Version)
			caseRow["right"], caseRow["decision"] = stringValue(string(current.Right)), stringValue(string(current.Decision))
			caseRow["updatedAt"] = timestamp(current.UpdatedAt)
			caseRow["subject"], caseRow["trip"] = stringValue(string(current.Scope.Subject)), stringValue(string(current.Scope.Trip))
			put(t, caseRow)
			aggregate, initActions, err := store.newAckAggregateActions(current.ID, current.Version)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: initActions}); err != nil {
				t.Fatal(err)
			}
			var auth deliveryAckAuthorization
			if err := json.Unmarshal([]byte(text(f.ackAuth, "payload")), &auth); err != nil {
				t.Fatal(err)
			}
			identity := auth.deliveryIdentity
			control := ackPostControlKey(f.pk, identity)
			ref := func() privacy.Ref { return privacy.NewCorrelation().ID() }
			acquire := func(t *testing.T, invocation privacy.Ref) (requesthttp.AckAttempt, ackPostSession) {
				t.Helper()
				session := ackPostSession{
					ID: ref(), Actor: identity.Recipient, Channel: auth.Channel, Version: 1,
					Permission: "ACK_DELIVERY", ValidFrom: f.now.Add(-time.Hour), ExpiresAt: f.now.Add(time.Hour),
				}
				if strings.HasPrefix(expirySource, "runtime-before-authority-") {
					session.ValidFrom = f.now.Add(-3 * time.Hour)
				}
				if mode == "neutral" {
					session.Binding = identity
				}
				put(t, deliveryRow(t, key("DELIVERY_SESSION", string(session.ID)), session))
				a := requesthttp.AckAttempt{Session: session.ID, Actor: session.Actor, Channel: session.Channel,
					Fence: ref(), Invocation: invocation, Generation: identity.Generation}
				if !strings.HasPrefix(scenario, "prepared/") {
					put(t, deliveryRow(t, ackPostControlKey(f.pk, identity), ackPostOwner{identity, a.Session, a.Channel, a.Fence, a.Invocation, "ACK_DELIVERY", "ACQUIRED", 0, ""}))
				}
				return a, session
			}
			executionCtx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			const budget = 400 * time.Millisecond
			requestCtx := executionCtx
			post := requesthttp.NewAckPost(store.ReserveAckPost)
			invoke := func(t *testing.T, a requesthttp.AckAttempt, opaqueKey string, version uint64) error {
				body := fmt.Sprintf(`{"deliveryId":%q,"responseVersion":%d,"ordinals":[]}`, identity.DeliveryID, version)
				r := httptest.NewRequest("POST", "/", strings.NewReader(body))
				r.SetPathValue("id", string(current.ID))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Idempotency-Key", opaqueKey)
				w := httptest.NewRecorder()
				w.Code = 0
				err := post(w, r.WithContext(requesthttp.WithAckAttempt(requestCtx, a)))
				if w.Code != 0 || w.Body.Len() != 0 {
					t.Error("la reserva escribió una respuesta HTTP")
				}
				return err
			}
			const firstKey = "opaque-ack-key-001"
			if strings.HasPrefix(expirySource, "runtime-gateway-") {
				auth.InvocationID = AckInvocationRef(ackTestRuntimeID)
			}
			a, session := acquire(t, auth.InvocationID)
			expect := func(t *testing.T, a requesthttp.AckAttempt, k string, v uint64, want error) {
				t.Helper()
				if err := invoke(t, a, k, v); !errors.Is(err, want) {
					t.Fatalf("esperaba %v, obtuve %v", want, err)
				}
			}
			resultKey := key(f.pk, "DELIVERY_ACK_RESULT#"+ackPostGeneration(identity))
			firstIdempotencyKey := key(f.pk, "DELIVERY_ACK_KEY#"+ackPostGeneration(identity)+"#"+ackPostHash([]byte(firstKey)))
			assertNoAck := func(t *testing.T, a requesthttp.AckAttempt) {
				t.Helper()
				for _, absent := range []item{
					resultKey, firstIdempotencyKey,
					key(f.pk, text(f.link, "SK")), key(f.pk, text(f.ack, "SK")),
					key(f.pk, "DELIVERY_ACK_POST#"+string(a.Invocation)),
				} {
					if row, err := store.get(ctx, absent); err != nil || len(row) != 0 {
						t.Fatalf("el rechazo dejó una escritura de acuse: %v", err)
					}
				}
				binding, err := store.get(ctx, ackAggregateKey(f.pk, current.Version))
				if err != nil || len(binding) == 0 || unsigned(binding, "sequence") != 0 {
					t.Fatalf("el rechazo alteró la secuencia de auditoría: %v", err)
				}
				events, err := client.Query(ctx, &dynamodb.QueryInput{
					TableName: &table, ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("PK = :pk"),
					ExpressionAttributeValues: item{":pk": stringValue(privacyOutboxPK)},
				})
				if err != nil || len(events.Items) != 0 {
					t.Fatalf("el rechazo dejó eventos en el outbox: %v", err)
				}
			}
			if runtimeCase, ok := strings.CutPrefix(expirySource, "runtime-"); ok {
				if bootstrap == "" {
					bootstrap = buildBootstrap()
				}
				testAckRuntime(t, store, fault, table, f, control, identity, a, now, f.authority, firstKey, runtimeCase, bootstrap, put)
				return
			}

			if strings.HasPrefix(scenario, "prepared/") {
				testPreparedAckHTTP(t, preparedAckFixture{
					ctx: WithAckPostExecution(executionCtx, 3*time.Second), store: store, fault: fault,
					put: put, control: control, identity: identity, attempt: a, session: session,
					now: &now, authority: f.authority, opaqueKey: firstKey,
				}, expirySource)
				return
			}

			expect(t, a, firstKey, current.Version, privacy.Unavailable)
			assertNoAck(t, a)
			requestCtx = WithAckPostExecution(executionCtx, budget)
			marginSession := session
			marginSession.ExpiresAt = now.Add(budget / 2)
			put(t, deliveryRow(t, key("DELIVERY_SESSION", string(session.ID)), marginSession))
			expect(t, a, firstKey, current.Version, privacy.Conflict)
			assertNoAck(t, a)
			put(t, deliveryRow(t, key("DELIVERY_SESSION", string(session.ID)), session))
			expect(t, a, firstKey, current.Version-1, privacy.Conflict)
			now = session.ExpiresAt
			expect(t, a, firstKey, current.Version, privacy.TokenExpired)
			now = f.now
			noPermission := session
			noPermission.Permission = "READ_DELIVERY"
			put(t, deliveryRow(t, key("DELIVERY_SESSION", string(session.ID)), noPermission))
			expect(t, a, firstKey, current.Version, privacy.Forbidden)
			put(t, deliveryRow(t, key("DELIVERY_SESSION", string(session.ID)), session))
			// Conserva el orden canónico al introducir la revocación en el fixture.
			revokedAuthority := maps.Clone(f.authority)
			payload := text(f.authority, "payload")
			if !strings.Contains(payload, `"Revoked":false`) {
				t.Fatal("falta el campo de revocación en el fixture")
			}
			revokedAuthority["payload"] = stringValue(strings.Replace(payload, `"Revoked":false`, `"Revoked":true`, 1))
			put(t, revokedAuthority)
			expect(t, a, firstKey, current.Version, privacy.NotFound)
			put(t, f.authority)
			var receipt deliveryServiceReceipt
			if err := json.Unmarshal([]byte(text(f.receipt, "payload")), &receipt); err != nil {
				t.Fatal(err)
			}
			receipt.Status = "POSTING"
			put(t, deliveryRow(t, f.receipt, receipt))
			expect(t, a, firstKey, current.Version, privacy.Conflict)
			put(t, f.receipt)

			foreign := session
			foreign.ID, foreign.Actor = ref(), ref()
			put(t, deliveryRow(t, key("DELIVERY_SESSION", string(foreign.ID)), foreign))
			foreignAttempt := a
			foreignAttempt.Session, foreignAttempt.Actor = foreign.ID, foreign.Actor
			expect(t, foreignAttempt, firstKey, current.Version, privacy.NotFound)

			// Cada revocación ocurre después de las lecturas y antes del CAS.
			revoked := session
			revoked.Revoked = true
			sessionKey := key("DELIVERY_SESSION", string(session.ID))
			const revocationBudget = 4 * time.Second
			for _, race := range []struct {
				name string
				rows []item
				want privacy.Code
			}{
				{"session", []item{deliveryRow(t, sessionKey, revoked), revokedAuthority}, privacy.Unauthorized},
				{"permission", []item{deliveryRow(t, sessionKey, noPermission), revokedAuthority}, privacy.Forbidden},
				{"authority", []item{revokedAuthority}, privacy.NotFound},
			} {
				t.Run("concurrent_"+race.name, func(t *testing.T) {
					requestCtx = WithAckPostExecution(executionCtx, revocationBudget)
					t.Cleanup(func() {
						requestCtx = WithAckPostExecution(executionCtx, budget)
						fault.before = nil
						put(t, deliveryRow(t, sessionKey, session))
						put(t, f.authority)
					})
					writes := 0
					fault.before = func() {
						writes++
						for _, row := range race.rows {
							put(t, row)
						}
					}
					expect(t, a, firstKey, current.Version, race.want)
					if writes != 1 {
						t.Fatalf("el rechazo debe resolverse sin repetir el CAS: %d", writes)
					}
					assertNoAck(t, a)
				})
			}

			// La autoridad vence entre la preparación del sobre y el envío del CAS.
			shortAuthority := maps.Clone(f.authority)
			originalExpiry := f.now.Add(time.Hour).Format(time.RFC3339Nano)
			if !strings.Contains(payload, originalExpiry) {
				t.Fatal("falta el vencimiento de autoridad en el fixture")
			}
			shortAuthority["payload"] = stringValue(strings.Replace(payload, originalExpiry,
				f.now.Add(2500*time.Millisecond).Format(time.RFC3339Nano), 1))
			put(t, shortAuthority)
			step = time.Second
			fault.before = func() { t.Fatal("se intentó escribir después de expirar la autoridad") }
			expect(t, a, firstKey, current.Version, privacy.NotFound)
			fault.before = nil
			assertNoAck(t, a)
			step, now = 0, f.now
			put(t, f.authority)

			shortSession := session
			shortSession.ExpiresAt = now.Add(1500 * time.Millisecond)
			put(t, deliveryRow(t, key("DELIVERY_SESSION", string(session.ID)), shortSession))
			step = time.Second
			expect(t, a, firstKey, current.Version, privacy.TokenExpired)
			// La tercera muestra permite preparar el 201. La cuarta precede el envío.
			now = f.now
			shortSession.ExpiresAt = now.Add(2500 * time.Millisecond)
			put(t, deliveryRow(t, key("DELIVERY_SESSION", string(session.ID)), shortSession))
			fault.before = func() { t.Fatal("se intentó escribir después de expirar la sesión") }
			expect(t, a, firstKey, current.Version, privacy.TokenExpired)
			fault.before = nil
			assertNoAck(t, a)
			step = 0
			put(t, deliveryRow(t, key("DELIVERY_SESSION", string(session.ID)), session))
			step = time.Second
			expectedCommit := now.Add(2 * step)
			if lateFirst {
				expiry := now.Add(10 * time.Second)
				want := privacy.TokenExpired
				if expirySource == "session" {
					shortSession.ExpiresAt = expiry
					put(t, deliveryRow(t, sessionKey, shortSession))
				} else {
					shortAuthority["payload"] = stringValue(strings.Replace(payload, originalExpiry, expiry.Format(time.RFC3339Nano), 1))
					put(t, shortAuthority)
					want = privacy.NotFound
				}

				var flushCommit func() error
				fault.commit = func(local context.Context, in *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
					if flushCommit != nil {
						t.Fatal("se intentó enviar otro CAS con el primer acuse pendiente")
					}
					// Retiene el envío recibido antes de llamar a DynamoDB. El
					// contexto de la tabla permite ejecutarlo tras vencer el local.
					flushCommit = func() error {
						_, err := client.TransactWriteItems(ctx, in, options...)
						return err
					}
					<-local.Done()
					if !errors.Is(local.Err(), context.DeadlineExceeded) {
						t.Fatalf("el CAS local debe vencer por plazo: %v", local.Err())
					}
					now, step = expiry, 0
					return nil, local.Err()
				}
				expect(t, a, firstKey, current.Version, want)
				if flushCommit == nil {
					t.Fatal("el primer CAS no llegó a la barrera")
				}
				assertNoAck(t, a)
				pending, err := store.get(ctx, control)
				var owner ackPostOwner
				if err != nil || !decodeDeliveryPayload(text(pending, "payload"), maxDeliveryPayload, &owner) ||
					owner.State != "ACQUIRED" || owner.Fence != a.Fence || owner.Invocation != a.Invocation {
					t.Fatalf("el envío pendiente alteró el control adquirido: %v", err)
				}
				evidenceRows, err := client.Query(ctx, &dynamodb.QueryInput{
					TableName: &table, ConsistentRead: aws.Bool(true),
					KeyConditionExpression:    aws.String("PK = :pk AND begins_with(SK, :prefix)"),
					ExpressionAttributeValues: item{":pk": stringValue(f.pk), ":prefix": stringValue("DELIVERY_ACK#")},
				})
				if err != nil || len(evidenceRows.Items) != 0 {
					t.Fatalf("el envío pendiente dejó evidencia: %v", err)
				}
				if err := flushCommit(); err != nil {
					t.Fatalf("la transacción despachada no se confirmó tarde: %v", err)
				}
				fault.commit = nil
				// Restablece la vigencia del fixture para probar el 409 por
				// ocupación con guardas válidas y el reloj aún adelantado.
				put(t, deliveryRow(t, sessionKey, session))
				put(t, f.authority)
			} else {
				fault.loseReply = true
				expect(t, a, firstKey, current.Version, nil)
				fault.loseReply = false
			}
			step = 0
			first, err := store.get(ctx, resultKey)
			if err != nil || len(first) == 0 {
				t.Fatalf("resultado faltante: %v", err)
			}
			var result ackPostResult
			if err := json.Unmarshal([]byte(text(first, "payload")), &result); err != nil {
				t.Fatal(err)
			}
			evidenceRow, err := store.get(ctx, key(f.pk, "DELIVERY_ACK#"+string(result.Evidence)))
			var evidence deliveryAcknowledgement
			if err != nil || !decodeDeliveryPayload(text(evidenceRow, "payload"), maxDeliveryPayload, &evidence) ||
				result.Status != http.StatusCreated || !result.AcknowledgedAt.Equal(expectedCommit) ||
				!evidence.AcknowledgedAt.Equal(expectedCommit) {
				t.Fatalf("resultado y evidencia deben usar la fecha del commit: %v", err)
			}
			controlRow, err := store.get(ctx, control)
			var posting ackPosting
			if err != nil || !decodeDeliveryPayload(text(controlRow, "payload"), maxDeliveryPayload, &posting) {
				t.Fatalf("reserva POSTING inválida: %v", err)
			}
			receiptRow, err := store.get(ctx, key(f.pk, "DELIVERY_ACK_POST#"+string(a.Invocation)))
			envelope := fmt.Sprintf(`{"statusCode":201,"headers":{"Cache-Control":"no-store","Content-Type":"application/json","X-Correlation-Id":%q},"body":%q}`,
				posting.Correlation, fmt.Sprintf(`{"acknowledgedAt":%q}`, expectedCommit.Format(time.RFC3339Nano)))
			if err != nil || posting.State != "POSTING" || posting.Fence != a.Fence || posting.Invocation != a.Invocation ||
				posting.ResponseHash != ackPostHash([]byte(envelope)) || text(receiptRow, "payload") != text(controlRow, "payload") {
				t.Fatalf("la reserva no acredita el sobre 201 exacto: %v", err)
			}
			outbox, err := store.get(ctx, key(privacyOutboxPK, string(result.Event)))
			event, ok := decodeAuditEnvelope([]byte(text(outbox, "event")))
			if err != nil || !ok || event.Aggregate != aggregate || event.Version != 1 ||
				!event.OccurredAt.Equal(result.AcknowledgedAt) || (event.Actor == a.Actor) != (mode == "ordinary") {
				t.Fatalf("evento inválido: %v", err)
			}
			expect(t, a, firstKey, current.Version, privacy.Conflict)
			if lateFirst {
				other := a
				other.Fence, other.Invocation = ref(), ref()
				expect(t, other, "opaque-ack-key-002", current.Version, privacy.Conflict)
				for _, unchanged := range []struct {
					key, before item
				}{
					{control, controlRow}, {resultKey, first},
					{key(f.pk, "DELIVERY_ACK#"+string(result.Evidence)), evidenceRow},
					{key(f.pk, "DELIVERY_ACK_POST#"+string(other.Invocation)), nil},
				} {
					row, err := store.get(ctx, unchanged.key)
					if err != nil || text(row, "payload") != text(unchanged.before, "payload") ||
						(unchanged.before == nil && len(row) != 0) {
						t.Fatalf("el reintento alteró la reserva o la evidencia: %v", err)
					}
				}
				link, err := store.get(ctx, key(f.pk, text(f.link, "SK")))
				var binding deliveryAcknowledgementLink
				if err != nil || !decodeDeliveryPayload(text(link, "payload"), maxDeliveryPayload, &binding) ||
					binding.deliveryIdentity != identity || binding.EvidenceID != result.Evidence {
					t.Fatalf("el vínculo del primer acuse debe conservar la evidencia exacta: %v", err)
				}
				sequence, err := store.get(ctx, ackAggregateKey(f.pk, current.Version))
				if err != nil || unsigned(sequence, "sequence") != 1 {
					t.Fatalf("el reintento duplicó el crédito de auditoría: %v", err)
				}
				events, err := client.Query(ctx, &dynamodb.QueryInput{
					TableName: &table, ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("PK = :pk"),
					ExpressionAttributeValues: item{":pk": stringValue(privacyOutboxPK)},
				})
				if err != nil || len(events.Items) != 1 {
					t.Fatalf("el reintento duplicó el evento del primer acuse: %v", err)
				}
				return
			}

			now = now.Add(time.Minute)
			activeKey := key(f.pk, "DELIVERY_ACTIVE")
			previous := activeDelivery{deliveryIdentity: identity, Status: "USABLE"}
			replacement := previous
			replacement.Generation++
			replaced, _ := acquire(t, ref())
			fault.before = func() {
				put(t, deliveryRow(t, activeKey, replacement))
			}
			denial := privacy.NotFound
			if mode == "neutral" {
				denial = privacy.Unauthorized
			}
			expect(t, replaced, firstKey, current.Version, denial)
			fault.before = nil
			for _, absent := range []item{
				key(f.pk, "DELIVERY_ACK_POST#"+string(replaced.Invocation)),
				key(f.pk, "DELIVERY_ACK_RESULT#"+ackPostGeneration(replacement.deliveryIdentity)),
			} {
				if row, err := store.get(ctx, absent); err != nil || len(row) != 0 {
					t.Fatalf("la sustitución dejó una reserva o resultado: %v", err)
				}
			}
			put(t, f.active)
			replay, _ := acquire(t, ref())
			stale := replay
			stale.Fence = a.Fence
			expect(t, stale, firstKey, current.Version, privacy.Conflict)
			results := make(chan error, 2)
			for _, k := range []string{firstKey, "opaque-ack-key-002"} {
				go func() { results <- invoke(t, replay, k, current.Version) }()
			}
			successes := 0
			for range 2 {
				if err := <-results; err == nil {
					successes++
				} else if !errors.Is(err, privacy.Conflict) {
					t.Errorf("resultado concurrente: %v", err)
				}
			}
			if successes != 1 {
				t.Fatalf("reservas concurrentes confirmadas: %d", successes)
			}
			replay, _ = acquire(t, ref())
			fault.loseReply = true
			expect(t, replay, "opaque-ack-key-003", current.Version, nil)
			fault.loseReply = false
			after, err := store.get(ctx, resultKey)
			if err != nil || text(after, "payload") != text(first, "payload") {
				t.Fatalf("el replay cambió el resultado: %v", err)
			}
			binding, err := store.get(ctx, ackAggregateKey(f.pk, current.Version))
			if err != nil || unsigned(binding, "sequence") != 1 {
				t.Fatalf("el replay emitió auditoría adicional: %v", err)
			}

			for _, late := range []struct {
				name                          string
				delay                         time.Duration
				lost, unreliable, duringProof bool
				want                          privacy.Code
			}{
				{"session", 3 * time.Second, false, false, false, privacy.TokenExpired},
				{"authority", 4 * time.Second, true, false, false, privacy.NotFound},
				{"proof_after_expiry", 4 * time.Second, true, false, true, privacy.NotFound},
				{"clock", 0, false, true, false, privacy.Unavailable},
			} {
				t.Run(late.name, func(t *testing.T) {
					now = f.now.Add(time.Minute)
					reserved, activeSession := acquire(t, ref())
					if late.name == "session" {
						activeSession.ExpiresAt = now.Add(2 * time.Second)
						put(t, deliveryRow(t, key("DELIVERY_SESSION", string(activeSession.ID)), activeSession))
					}
					if late.want == privacy.NotFound {
						row := maps.Clone(f.authority)
						row["payload"] = stringValue(strings.Replace(payload, originalExpiry,
							now.Add(3*time.Second).Format(time.RFC3339Nano), 1))
						put(t, row)
					}
					fault.loseReply = late.lost
					delayConfirmation := func() {
						now = now.Add(late.delay)
						clockFailed = late.unreliable
					}
					if late.duringProof {
						fault.afterProof = delayConfirmation
					} else {
						fault.after = delayConfirmation
					}
					if err := invoke(t, reserved, firstKey, current.Version); !errors.Is(err, late.want) {
						t.Fatalf("esperaba %v, obtuve %v", late.want, err)
					}
					fault.after, fault.afterProof, fault.loseReply, clockFailed = nil, nil, false, false
					now = f.now.Add(time.Minute)
					put(t, f.authority)
					owner, err := store.get(ctx, control)
					receipt, proofErr := store.get(ctx, key(f.pk, "DELIVERY_ACK_POST#"+string(reserved.Invocation)))
					var pending ackPosting
					if err != nil || proofErr != nil || !decodeDeliveryPayload(text(owner, "payload"), maxDeliveryPayload, &pending) ||
						pending.State != "POSTING" || pending.Invocation != reserved.Invocation ||
						text(receipt, "payload") != text(owner, "payload") {
						t.Fatal("la confirmación tardía debe conservar la ocupación exacta")
					}
					if err := invoke(t, reserved, firstKey, current.Version); !errors.Is(err, privacy.Conflict) {
						t.Fatalf("el reintento adoptó el POSTING incierto: %v", err)
					}
				})
			}

			// La activación conserva la versión de respuesta y crea un vínculo y un GET propios.
			identity = replacement.deliveryIdentity
			identity.DeliveryID = ref()
			if mode == "neutral" {
				identity.Recipient = ref()
			}
			readPayload := func(row item, target any) {
				t.Helper()
				if err := json.Unmarshal([]byte(text(row, "payload")), target); err != nil {
					t.Fatal(err)
				}
			}
			var delivery privateDelivery
			readPayload(f.delivery, &delivery)
			delivery.DeliveryID, delivery.Generation, delivery.Recipient = identity.DeliveryID, identity.Generation, identity.Recipient
			put(t, deliveryRow(t, key(f.pk, "DELIVERY#"+string(identity.DeliveryID)), delivery))
			put(t, deliveryRow(t, key(f.pk, "DELIVERY_RESPONSE"), delivery.deliveryResponse))
			if mode == "neutral" {
				var authority neutralDeliveryAuthority
				readPayload(f.authority, &authority)
				authority.deliveryIdentity = identity
				put(t, deliveryRow(t, key(f.pk, "NEUTRAL_AUTHORITY#"+string(identity.DeliveryID)), authority))
				var decision privateDeliveryDecision
				readPayload(f.decisionRow, &decision)
				decision.Recipient = identity.Recipient
				put(t, deliveryRow(t, deliveryDecisionKey(f.pk), decision))
				caseRow["decisionDeliveryRecipient"] = stringValue(string(identity.Recipient))
				put(t, caseRow)
			}
			put(t, deliveryRow(t, activeKey, activeDelivery{identity, "USABLE"}))
			readPayload(f.receipt, &receipt)
			receipt.deliveryIdentity, receipt.ReceiptID, receipt.ConfirmedAt = identity, ref(), now
			put(t, deliveryRow(t, key(f.pk, "DELIVERY_SERVICE#"+string(identity.DeliveryID)+"#0"), receipt))
			now = now.Add(time.Second)
			auth.deliveryIdentity, auth.InvocationID, auth.EvidenceID = identity, ref(), ref()
			auth.AuthenticatedActor, auth.AuthenticatedAt = identity.Recipient, now
			put(t, deliveryRow(t, key(f.pk, "DELIVERY_ACK_AUTH#"+string(auth.InvocationID)), auth))
			next, _ := acquire(t, auth.InvocationID)
			expect(t, next, firstKey, current.Version, nil)

			nextResultKey := key(f.pk, "DELIVERY_ACK_RESULT#"+ackPostGeneration(identity))
			nextRow, err := store.get(ctx, nextResultKey)
			var nextResult ackPostResult
			if err != nil || !decodeDeliveryPayload(text(nextRow, "payload"), maxDeliveryPayload, &nextResult) ||
				nextResult.deliveryIdentity != identity || nextResult.Evidence != auth.EvidenceID ||
				nextResult.Status != http.StatusCreated || !nextResult.AcknowledgedAt.Equal(now) ||
				!nextResult.AcknowledgedAt.After(result.AcknowledgedAt) || nextResult.Event == result.Event {
				t.Fatalf("resultado de la generación nueva inválido: %v", err)
			}
			nextEvidenceRow, err := store.get(ctx, key(f.pk, "DELIVERY_ACK#"+string(nextResult.Evidence)))
			var nextEvidence deliveryAcknowledgement
			if err != nil || !decodeDeliveryPayload(text(nextEvidenceRow, "payload"), maxDeliveryPayload, &nextEvidence) ||
				!nextEvidence.same(delivery) || nextEvidence.AuthenticatedActor != identity.Recipient ||
				nextEvidence.EvidenceID != nextResult.Evidence || !nextEvidence.AcknowledgedAt.Equal(now) ||
				len(nextEvidence.ServiceReceipts) != 1 || nextEvidence.ServiceReceipts[0] != receipt.ReceiptID {
				t.Fatalf("evidencia de la generación nueva inválida: %v", err)
			}
			nextControl, err := store.get(ctx, ackPostControlKey(f.pk, identity))
			var nextPosting ackPosting
			if err != nil || !decodeDeliveryPayload(text(nextControl, "payload"), maxDeliveryPayload, &nextPosting) ||
				nextPosting.State != "POSTING" || nextPosting.deliveryIdentity != identity ||
				nextPosting.Fence != next.Fence || nextPosting.Invocation != next.Invocation ||
				nextPosting.Session != next.Session || nextPosting.KeyHash != posting.KeyHash {
				t.Fatalf("reserva de la generación nueva inválida: %v", err)
			}
			nextOutbox, err := store.get(ctx, key(privacyOutboxPK, string(nextResult.Event)))
			nextEvent, ok := decodeAuditEnvelope([]byte(text(nextOutbox, "event")))
			if err != nil || !ok || nextEvent.Aggregate != aggregate || nextEvent.Version != 2 ||
				!nextEvent.OccurredAt.Equal(now) || (nextEvent.Actor == next.Actor) != (mode == "ordinary") {
				t.Fatalf("evento de la generación nueva inválido: %v", err)
			}
			for _, historical := range []item{first, evidenceRow, outbox} {
				row, err := store.get(ctx, key(text(historical, "PK"), text(historical, "SK")))
				if err != nil || len(row) == 0 || text(row, "payload") != text(historical, "payload") ||
					text(row, "event") != text(historical, "event") {
					t.Fatalf("cambió el historial de la generación anterior: %v", err)
				}
			}
			binding, err = store.get(ctx, ackAggregateKey(f.pk, current.Version))
			if err != nil || unsigned(binding, "sequence") != 2 {
				t.Fatalf("la generación nueva no añadió exactamente un evento: %v", err)
			}

		})
	}
}

type preparedAckFixture struct {
	ctx       context.Context
	store     *DynamoDB
	fault     *ackPostFaultClient
	put       func(*testing.T, item)
	control   item
	identity  deliveryIdentity
	attempt   requesthttp.AckAttempt
	session   ackPostSession
	now       *time.Time
	authority item
	opaqueKey string
}

func testAckInvocation(t *testing.T, ctx context.Context, id string) ackruntime.Invocation {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/2018-06-01/runtime/invocation/next" {
			t.Error("llamada inesperada al Runtime")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Lambda-Runtime-Aws-Request-Id", id)
	}))
	t.Cleanup(server.Close)
	api, err := ackruntime.New(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	resp, inv, err := api.Next(ctx)
	if err != nil || inv.ID() != id {
		t.Fatalf("no se obtuvo la invocación de prueba: %v", err)
	}
	_ = resp.Body.Close()
	return inv
}

func testPreparedAckHTTP(t *testing.T, f preparedAckFixture, scenario string) {
	t.Helper()
	invocations := map[privacy.Ref]ackruntime.Invocation{
		f.attempt.Invocation: testAckInvocation(t, f.ctx, string(f.attempt.Invocation)),
	}
	post := requesthttp.NewPreparedAckPost(func(ctx context.Context, request privacy.Ref, ingress requesthttp.AckIngress, key string, cmd requesthttp.AckCommand, correlation privacy.Correlation) error {
		_, err := f.store.PrepareAckPost(ctx, request, invocations[ingress.Invocation], ingress, key, cmd, correlation)
		return err
	})
	invoke := func(ctx context.Context, attempt requesthttp.AckAttempt, version uint64) error {
		body := fmt.Sprintf(`{"deliveryId":%q,"responseVersion":%d,"ordinals":[]}`, f.identity.DeliveryID, version)
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		r.SetPathValue("id", string(f.identity.RequestID))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", f.opaqueKey)
		r.Header.Set("X-Invocation-Id", string(attempt.Invocation))
		w := httptest.NewRecorder()
		w.Code = 0
		err := post(w, r.WithContext(ctx))
		if w.Code != 0 || w.Body.Len() != 0 || len(w.Header()) != 0 {
			t.Error("el adaptador escribió el sobre HTTP")
		}
		return err
	}
	private := func(a requesthttp.AckAttempt) context.Context {
		return requesthttp.WithAckIngress(f.ctx, requesthttp.AckIngress{
			Session: a.Session, Actor: a.Actor, Channel: a.Channel, Invocation: a.Invocation, Generation: a.Generation,
		})
	}
	a := f.attempt
	version := f.identity.ResponseVersion
	if err := invoke(private(a), a, version); !errors.Is(err, privacy.Conflict) {
		t.Fatalf("control ausente: %v", err)
	}
	if row, err := f.store.get(f.ctx, f.control); err != nil || len(row) != 0 {
		t.Fatalf("se creó un control ausente: %v", err)
	}
	f.put(t, deliveryRow(t, f.control, ackInitialControl{f.identity, "AVAILABLE", 0}))
	for _, test := range []struct {
		ctx     context.Context
		version uint64
		want    error
	}{
		{requesthttp.WithAckAttempt(f.ctx, a), version, privacy.Unauthorized},
		{private(a), version - 1, privacy.Conflict},
	} {
		if err := invoke(test.ctx, a, test.version); !errors.Is(err, test.want) {
			t.Fatalf("esperaba %v, obtuve %v", test.want, err)
		}
		row, err := f.store.get(f.ctx, f.control)
		if err != nil || !initialAckControl(row, f.identity) {
			t.Fatalf("rechazo ocupó el control: %v", err)
		}
	}

	pk := text(f.control, "PK")
	if scenario == "auth_guard" {
		authKey := key(pk, "DELIVERY_ACK_AUTH#"+string(a.Invocation))
		original, err := f.store.get(f.ctx, authKey)
		var auth deliveryAckAuthorization
		if err != nil || !decodeDeliveryPayload(text(original, "payload"), maxDeliveryPayload, &auth) {
			t.Fatalf("atestación sintética inválida: %v", err)
		}
		auth.Channel = privacy.NewCorrelation().ID()
		discordant := deliveryRow(t, authKey, auth)
		missing := a
		missing.Invocation = privacy.NewCorrelation().ID()
		invocations[missing.Invocation] = testAckInvocation(t, f.ctx, string(missing.Invocation))
		assertRejected := func(attempt requesthttp.AckAttempt, want error) {
			t.Helper()
			if err := invoke(private(attempt), attempt, version); !errors.Is(err, want) {
				t.Fatalf("esperaba %v, obtuve %v", want, err)
			}
			row, err := f.store.get(f.ctx, f.control)
			if err != nil || !initialAckControl(row, f.identity) {
				t.Fatalf("la atestación inválida ocupó el control: %v", err)
			}
			for _, prefix := range []string{"DELIVERY_ACK_ACQUIRE#", "DELIVERY_ACK_POST#"} {
				row, err := f.store.get(f.ctx, key(pk, prefix+string(attempt.Invocation)))
				if err != nil || len(row) != 0 {
					t.Fatalf("la atestación inválida dejó un comprobante: %v", err)
				}
			}
		}
		assertRejected(missing, privacy.Unavailable)
		f.put(t, discordant)
		assertRejected(a, privacy.Conflict)
		f.put(t, original)
		changed := false
		f.fault.commit = func(ctx context.Context, in *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
			for _, action := range in.TransactItems {
				if action.Update != nil && aws.ToString(action.Update.UpdateExpression) == "SET #field = :acquired" {
					f.put(t, discordant)
					changed = true
				}
			}
			return f.fault.Client.TransactWriteItems(ctx, in, options...)
		}
		assertRejected(a, privacy.Conflict)
		if !changed {
			t.Fatal("la atestación no cambió antes del CAS")
		}
		f.fault.commit = nil
		f.put(t, original)
	}
	if scenario == "unproven" {
		f.fault.loseReply, f.fault.failProof = true, true
		if err := invoke(private(a), a, version); !errors.Is(err, privacy.Unavailable) {
			t.Fatalf("adquisición incierta: %v", err)
		}
		row, err := f.store.get(f.ctx, f.control)
		var owner ackPostOwner
		if err != nil || !decodeDeliveryPayload(text(row, "payload"), maxDeliveryPayload, &owner) ||
			owner.State != "ACQUIRED" || owner.Invocation != a.Invocation || owner.ControlNumber != 1 {
			t.Fatalf("la adquisición incierta no conservó la cuarentena: %v", err)
		}
		if err := invoke(private(a), a, version); !errors.Is(err, privacy.Conflict) {
			t.Fatalf("el retry adoptó la cuarentena: %v", err)
		}
		return
	}
	if scenario == "foreign" {
		// Una reserva adquirida para la misma invocación, pero con otro fence,
		// no prueba que la llamada actual haya adquirido el control.
		f.put(t, deliveryRow(t, f.control, ackPostOwner{
			f.identity, a.Session, a.Channel, a.Fence, a.Invocation, "ACK_DELIVERY", "ACQUIRED", 1, "",
		}))
		if err := invoke(private(a), a, version); !errors.Is(err, privacy.Conflict) {
			t.Fatalf("intento ajeno: %v", err)
		}
		if row, err := f.store.get(f.ctx, key(pk, "DELIVERY_ACK_POST#"+string(a.Invocation))); err != nil || len(row) != 0 {
			t.Fatalf("intento ajeno reservó la salida: %v", err)
		}
		return
	}
	if scenario == "race" {
		other := a
		other.Invocation = privacy.NewCorrelation().ID()
		invocations[other.Invocation] = testAckInvocation(t, f.ctx, string(other.Invocation))
		var auth deliveryAckAuthorization
		row, err := f.store.get(f.ctx, key(pk, "DELIVERY_ACK_AUTH#"+string(a.Invocation)))
		if err != nil || !decodeDeliveryPayload(text(row, "payload"), maxDeliveryPayload, &auth) {
			t.Fatalf("atestación sintética inválida: %v", err)
		}
		auth.InvocationID, auth.EvidenceID = other.Invocation, privacy.NewCorrelation().ID()
		f.put(t, deliveryRow(t, key(pk, "DELIVERY_ACK_AUTH#"+string(other.Invocation)), auth))
		arrived, release := make(chan struct{}, 2), make(chan struct{})
		f.fault.commit = func(ctx context.Context, in *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
			for _, action := range in.TransactItems {
				if action.Update != nil && aws.ToString(action.Update.UpdateExpression) == "SET #field = :acquired" {
					arrived <- struct{}{}
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			}
			return f.fault.Client.TransactWriteItems(ctx, in, options...)
		}
		results := make(chan error, 2)
		go func() { results <- invoke(private(a), a, version) }()
		go func() { results <- invoke(private(other), other, version) }()
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		synchronized := true
		for range 2 {
			select {
			case <-arrived:
			case <-timer.C:
				synchronized = false
			}
			if !synchronized {
				break
			}
		}
		close(release)
		first, second := <-results, <-results
		if first != nil {
			first, second = second, first
		}
		if !synchronized || first != nil || !errors.Is(second, privacy.Conflict) {
			t.Fatalf("la carrera debe producir un solo ganador: %v, %v", first, second)
		}
		return
	}

	var want error
	lostReplies := 0
	proofs := 0
	revokedBetweenReads := false
	readResultAfterProof := false
	f.fault.afterProof = func() { proofs++ }
	switch scenario {
	case "order":
		var resultRead, serviceRead, auditRead bool
		f.fault.afterRead = func(primary item) {
			sk := text(primary, "SK")
			switch {
			case strings.HasPrefix(sk, "DELIVERY_ACK_RESULT#"):
				resultRead = true
			case strings.HasPrefix(sk, "DELIVERY_SERVICE#"):
				serviceRead = true
			case strings.HasPrefix(sk, "DELIVERY_ACK_AUDIT#"):
				auditRead = true
			default:
				return
			}
			if proofs == 0 {
				t.Errorf("se consultó una fila de salida antes de confirmar la adquisición")
			}
		}
		t.Cleanup(func() {
			if !resultRead || !serviceRead || !auditRead {
				t.Error("faltaron lecturas de salida bajo el fence")
			}
		})
	case "final_revocation":
		want = privacy.Unauthorized
		f.fault.afterRead = func(primary item) {
			if proofs != 2 || revokedBetweenReads || text(primary, "PK") != "DELIVERY_SESSION" {
				return
			}
			revokedBetweenReads = true
			revoked := f.session
			revoked.Revoked = true
			// La lectura final ya obtuvo la sesión vigente; las demás
			// lecturas aún no se ejecutan.
			f.put(t, deliveryRow(t, primary, revoked))
		}
	case "lost_acquire", "lost_posting", "lost_final":
		if scenario == "lost_final" {
			want = privacy.Unavailable
		}
		f.fault.commit = func(ctx context.Context, in *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
			phase := "lost_final"
			for _, action := range in.TransactItems {
				if action.Update == nil {
					continue
				}
				switch aws.ToString(action.Update.UpdateExpression) {
				case "SET #field = :acquired":
					phase = "lost_acquire"
				case "SET #field = :posting":
					phase = "lost_posting"
				}
			}
			out, err := f.fault.Client.TransactWriteItems(ctx, in, options...)
			if err == nil && phase == scenario {
				lostReplies++
				return nil, errors.New("respuesta de DynamoDB perdida")
			}
			return out, err
		}
	case "expired", "revoked", "hash", "hash_pair":
		f.fault.afterRead = func(primary item) {
			if proofs == 2 && strings.HasPrefix(text(primary, "SK"), "DELIVERY_ACK_RESULT#") {
				readResultAfterProof = true
			}
		}
		writes := 0
		f.fault.after = func() {
			writes++
			if writes != 2 {
				return
			}
			switch scenario {
			case "expired":
				*f.now = f.session.ExpiresAt
			case "revoked":
				revoked := maps.Clone(f.authority)
				revoked["payload"] = stringValue(strings.Replace(text(revoked, "payload"), `"Revoked":false`, `"Revoked":true`, 1))
				f.put(t, revoked)
			case "hash", "hash_pair":
				row, err := f.store.get(f.ctx, f.control)
				var posting ackPosting
				if err != nil || !decodeDeliveryPayload(text(row, "payload"), maxDeliveryPayload, &posting) {
					t.Fatalf("POSTING no verificable: %v", err)
				}
				mutated := strings.Repeat("0", 64)
				if posting.ResponseHash == mutated {
					t.Fatal("la mutación debe diferir del hash del sobre")
				}
				posting.ResponseHash = mutated
				f.put(t, deliveryRow(t, f.control, posting))
				if scenario == "hash_pair" {
					f.put(t, deliveryRow(t, key(pk, "DELIVERY_ACK_POST#"+string(a.Invocation)), posting))
				}
			}
		}
		want = map[string]error{"expired": privacy.TokenExpired, "revoked": privacy.NotFound, "hash": privacy.Unavailable, "hash_pair": privacy.Unavailable}[scenario]
	}
	err := invoke(private(a), a, version)
	if !errors.Is(err, want) {
		t.Fatalf("esperaba %v, obtuve %v", want, err)
	}
	if scenario == "lost_final" {
		var code privacy.Code
		if !errors.As(err, &code) || code.HTTPStatus() != http.StatusServiceUnavailable {
			t.Fatalf("la confirmación incierta debe corresponder a HTTP 503: %v", err)
		}
	}
	if scenario == "final_revocation" && !revokedBetweenReads {
		t.Fatal("la revocación no ocurrió entre las lecturas finales")
	}
	row, err := f.store.get(f.ctx, f.control)
	var posting ackPosting
	if err != nil || !decodeDeliveryPayload(text(row, "payload"), maxDeliveryPayload, &posting) ||
		posting.State != "POSTING" || posting.ControlNumber != 1 || posting.Fence == a.Fence || posting.Invocation != a.Invocation {
		t.Fatalf("POSTING durable inválido: %v", err)
	}
	if scenario == "hash_pair" && !readResultAfterProof {
		t.Fatal("la mutación coincidente debe superar la lectura de comprobantes y verificar el sobre")
	}
	if scenario == "hash" && readResultAfterProof {
		t.Fatal("los comprobantes discrepantes deben rechazarse antes de reconstruir el sobre")
	}
	if !strings.HasPrefix(scenario, "lost_") {
		return
	}
	if lostReplies != 1 || proofs != 2 {
		t.Fatalf("esperaba una pérdida aislada y dos lecturas de propiedad, obtuve %d y %d", lostReplies, proofs)
	}
	acquisitionKey := key(pk, "DELIVERY_ACK_ACQUIRE#"+string(a.Invocation))
	acquisition, err := f.store.get(f.ctx, acquisitionKey)
	owner := posting.ackPostOwner
	owner.State = "ACQUIRED"
	var acquired ackPostOwner
	if err != nil || !decodeDeliveryPayload(text(acquisition, "payload"), maxDeliveryPayload, &acquired) || acquired != owner {
		t.Fatalf("el comprobante de adquisición no pertenece al mismo intento: %v", err)
	}
	reservationKey := key(pk, "DELIVERY_ACK_POST#"+string(a.Invocation))
	reservation, err := f.store.get(f.ctx, reservationKey)
	if err != nil || text(reservation, "payload") != text(row, "payload") {
		t.Fatalf("el comprobante de reserva no coincide con POSTING: %v", err)
	}
	if err := invoke(private(a), a, version); !errors.Is(err, privacy.Conflict) {
		t.Fatalf("el reintento adoptó la reserva: %v", err)
	}
	for _, before := range []item{row, reservation, acquisition} {
		after, err := f.store.get(f.ctx, key(text(before, "PK"), text(before, "SK")))
		if err != nil || text(after, "payload") != text(before, "payload") {
			t.Fatalf("el reintento alteró la propiedad durable: %v", err)
		}
	}
	for _, query := range []dynamodb.QueryInput{
		{
			KeyConditionExpression:    aws.String("PK = :pk AND begins_with(SK, :prefix)"),
			ExpressionAttributeValues: item{":pk": stringValue(pk), ":prefix": stringValue("DELIVERY_ACK#")},
		},
		{
			KeyConditionExpression:    aws.String("PK = :pk"),
			ExpressionAttributeValues: item{":pk": stringValue(privacyOutboxPK)},
		},
	} {
		query.TableName, query.ConsistentRead = f.store.table, aws.Bool(true)
		out, err := f.fault.Query(f.ctx, &query)
		if err != nil || len(out.Items) != 1 {
			t.Fatalf("esperaba una sola evidencia y un solo evento: %v", err)
		}
	}
}

const ackTestRuntimeID = "00000000-0000-4000-8000-000000000001"

func testAckRuntime(t *testing.T, store *DynamoDB, fault *ackPostFaultClient, table string, fixture deliveryFixture, control item, identity deliveryIdentity,
	attempt requesthttp.AckAttempt, now time.Time, authority item, opaqueKey, mode, binary string, put func(*testing.T, item)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	put(t, deliveryRow(t, control, ackInitialControl{identity, "AVAILABLE", 0}))
	pk := text(control, "PK")
	checkClose := func(want error) {
		t.Helper()
		_, err := store.closeDeliveryConditions(ctx, pk, fixture.current, fixture.caseBinding, coverageRevision{})
		if err != want {
			t.Errorf("elegibilidad de CLOSE: esperado %v, obtenido %v", want, err)
		}
	}
	const runtimeID = ackTestRuntimeID
	acceptKey := key(pk, "DELIVERY_ACK_ACCEPT#"+runtimeID)
	resultKey := key(pk, "DELIVERY_ACK_RESULT#"+ackPostGeneration(identity))
	requestContext := map[string]any{"routeKey": AckRoute, "http": map[string]string{"method": "POST"}}
	var grantRef privacy.Ref
	resource := identity.RequestID
	simultaneousExpiry := strings.HasPrefix(mode, "gateway-authority-expiry-")
	shortExpiry := now.Add(time.Minute)
	if simultaneousExpiry {
		payload := text(authority, "payload")
		original := strconv.Quote(fixture.now.Add(time.Hour).Format(time.RFC3339Nano))
		if strings.Count(payload, original) != 1 {
			t.Fatal("falta el vencimiento exacto de la autoridad en el fixture")
		}
		authority = maps.Clone(authority)
		// Conservar el orden canónico exigido por el lector de autoridad neutra.
		authority["payload"] = stringValue(strings.Replace(payload, original, strconv.Quote(shortExpiry.Format(time.RFC3339Nano)), 1))
		put(t, authority)
	}
	verifyExpiryLink := func() error {
		reader := deliveryGuardReader{store: store}
		var session ackPostSession
		if err := reader.read(ctx, key("DELIVERY_SESSION", string(attempt.Session)), &session); err != nil {
			return err
		}
		grant, err := readAckGrant(ctx, &reader, grantRef, identity.RequestID, runtimeID)
		if err != nil || grant.Generation != identity.Generation || grant.Session != session.ID ||
			grant.SessionVersion != session.Version || !grant.ExpiresAt.Equal(shortExpiry) {
			return errors.New("grant durable discordante con el fixture")
		}
		current, _, delivery, err := reader.readAckDelivery(ctx, pk, identity.RequestID, session, grant.Generation)
		if err != nil || current != identity {
			return errors.New("enlace de entrega discordante con el fixture")
		}
		from, until, err := reader.authority(ctx, pk, delivery, current)
		if err != nil || from.After(now) || !until.Equal(shortExpiry) || !session.ExpiresAt.After(shortExpiry) {
			return errors.New("vigencias discordantes con el fixture")
		}
		return nil
	}
	if strings.HasPrefix(mode, "gateway-") {
		decision := VerifiedAckDecision{
			RouteKey: AckRoute, Resource: resource, Session: attempt.Session,
			Actor: attempt.Actor, Channel: attempt.Channel, Generation: identity.Generation,
			ExpiresAt: now.Add(time.Hour),
		}
		activeKey := key(pk, "DELIVERY_ACTIVE")
		if mode == "gateway-success" {
			stale := decision
			stale.Generation++
			wrongResource := decision
			wrongResource.Resource = privacy.NewCorrelation().ID()
			wrongActor := decision
			wrongActor.Actor = privacy.NewCorrelation().ID()
			assertRejected := func(candidate VerifiedAckDecision, want error) {
				t.Helper()
				ref := privacy.NewCorrelation().ID()
				if err := store.issueAckGatewayGrant(ctx, ref, candidate); !errors.Is(err, want) {
					t.Fatalf("emisión inválida: esperado %v, obtenido %v", want, err)
				}
				if row, err := store.get(ctx, ackGrantKey(ref)); err != nil || len(row) != 0 {
					t.Fatalf("la emisión rechazada dejó un permiso durable: %v", err)
				}
			}
			for _, candidate := range []VerifiedAckDecision{stale, wrongResource, wrongActor} {
				assertRejected(candidate, privacy.Unauthorized)
			}
			original, err := store.get(ctx, activeKey)
			if err != nil {
				t.Fatal(err)
			}
			changed := identity
			changed.Generation++
			fault.before = func() { put(t, deliveryRow(t, activeKey, activeDelivery{deliveryIdentity: changed, Status: "USABLE"})) }
			assertRejected(decision, privacy.Conflict)
			fault.before = nil
			put(t, original)
		}
		if simultaneousExpiry || strings.HasPrefix(mode, "gateway-expiry-") {
			decision.ExpiresAt = shortExpiry
		}
		authorizer, err := store.AuthorizeAckGateway(ctx, decision)
		if err != nil {
			t.Fatal(err)
		}
		requestContext["authorizer"] = authorizer
		grantRef = privacy.Ref(authorizer.Lambda["privacyGrantRef"].(string))
		if simultaneousExpiry {
			if err := verifyExpiryLink(); err != nil {
				t.Fatal(err)
			}
		}
		switch mode {
		case "gateway-wrong-resource":
			resource = privacy.NewCorrelation().ID()
		case "gateway-stale-generation":
			changed := identity
			changed.Generation++
			put(t, deliveryRow(t, activeKey, activeDelivery{deliveryIdentity: changed, Status: "USABLE"}))
		}
		if mode == "gateway-wrong-session" {
			primary := key("DELIVERY_SESSION", string(attempt.Session))
			row, err := store.get(ctx, primary)
			var session ackPostSession
			if err != nil || !decodeDeliveryPayload(text(row, "payload"), maxDeliveryPayload, &session) {
				t.Fatal("sesión inválida")
			}
			session.Version++
			put(t, deliveryRow(t, primary, session))
		}
	}
	encodedIngress, err := json.Marshal(requesthttp.AckIngress{
		Grant:   grantRef,
		Session: attempt.Session, Actor: attempt.Actor, Channel: attempt.Channel, Generation: attempt.Generation,
		Invocation: attempt.Invocation,
	})
	if err != nil {
		t.Fatal(err)
	}
	revocationID := privacy.NewCorrelation().ID()
	var authorityVersion struct{ Version uint64 }
	if err := json.Unmarshal([]byte(text(authority, "payload")), &authorityVersion); err != nil {
		t.Fatal(err)
	}
	revocation, err := json.Marshal(map[string]any{"Request": identity.RequestID, "Delivery": identity.DeliveryID,
		"ID": revocationID, "Version": authorityVersion.Version})
	if err != nil {
		t.Fatal(err)
	}
	var futureAuthority []byte
	if mode == "future-authority" {
		var payload map[string]json.RawMessage
		if err := json.Unmarshal([]byte(text(authority, "payload")), &payload); err != nil {
			t.Fatal(err)
		}
		payload["ValidFrom"] = json.RawMessage(strconv.Quote(now.Add(time.Minute).Format(time.RFC3339Nano)))
		updated, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		futureAuthority, err = json.Marshal(map[string]string{
			"PK": text(authority, "PK"), "SK": text(authority, "SK"), "payload": string(updated),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	event, err := json.Marshal(map[string]any{
		"version": "2.0", "routeKey": AckRoute,
		"requestContext": requestContext,
		"pathParameters": map[string]string{"id": string(resource)},
		"headers": map[string]string{"Idempotency-Key": opaqueKey, "Content-Type": "application/json",
			"X-Invocation-Id": "forged-runtime-id", "X-Actor": "forged-actor"},
		"body": fmt.Sprintf(`{"deliveryId":%q,"responseVersion":%d,"ordinals":[]}`, identity.DeliveryID, identity.ResponseVersion),
	})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	const next = "/2018-06-01/runtime/invocation/next"
	response := "/2018-06-01/runtime/invocation/" + runtimeID + "/response"
	var mu sync.Mutex
	var calls []string
	var postedHash string
	wantStatus := http.StatusCreated
	wantCode := privacy.Code("")
	switch mode {
	case "revoked", "future-authority", "permit-conflict-revoked", "before-authority-before-permit", "before-authority-after-permit":
		wantStatus, wantCode = http.StatusNotFound, privacy.NotFound
	case "expiry", "expiry-after-permit":
		wantStatus, wantCode = http.StatusUnauthorized, privacy.TokenExpired
	case "before-start-before-permit", "before-start-after-permit", "gateway-wrong-resource", "gateway-wrong-session", "gateway-stale-generation", "gateway-revoked-before-permit",
		"gateway-expiry-resolution", "gateway-expiry-acquire", "gateway-expiry-commit", "gateway-expiry-after-permit":
		wantStatus, wantCode = http.StatusUnauthorized, privacy.Unauthorized
	case "rollback-before-permit", "rollback-after-permit":
		wantStatus, wantCode = http.StatusServiceUnavailable, privacy.Unavailable
	}
	if simultaneousExpiry {
		wantStatus, wantCode = http.StatusNotFound, privacy.NotFound
	}
	var concurrent ackruntime.Invocation
	if mode == "success" {
		concurrent = testAckInvocation(t, ctx, "synthetic-concurrent-runtime")
	}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		ordinal := len(calls)
		mu.Unlock()
		switch {
		case ordinal == 1 && r.Method == http.MethodGet && r.URL.Path == next:
			w.Header().Set("Lambda-Runtime-Aws-Request-Id", runtimeID)
			w.Header().Set("Lambda-Runtime-Deadline-Ms", strconv.FormatInt(time.Now().Add(15*time.Second).UnixMilli(), 10))
			if _, err := w.Write(event); err != nil {
				t.Error(err)
			}
		case ordinal == 2 && r.Method == http.MethodPost && r.URL.Path == response:
			var envelope struct {
				StatusCode int
				Body       string
				Headers    map[string]string
			}
			data, err := io.ReadAll(r.Body)
			if err != nil || json.Unmarshal(data, &envelope) != nil || envelope.StatusCode != wantStatus ||
				envelope.Headers["Cache-Control"] != "no-store" || envelope.Headers["Content-Type"] != "application/json" ||
				len(envelope.Headers) != 3 || !requesthttp.ValidAckRef(privacy.Ref(envelope.Headers["X-Correlation-Id"])) ||
				strings.Contains(string(data), string(identity.RequestID)) || strings.Contains(string(data), string(identity.Recipient)) ||
				strings.Contains(string(data), string(identity.DeliveryID)) || strings.Contains(string(data), opaqueKey) {
				t.Error("sobre HTTP inválido o con datos internos")
			}
			var body map[string]json.RawMessage
			if json.Unmarshal([]byte(envelope.Body), &body) != nil {
				t.Error("cuerpo JSON inválido")
			}
			if wantCode == "" {
				if len(body) != 1 || len(body["acknowledgedAt"]) == 0 {
					t.Error("cuerpo 201 inválido")
				}
			} else if len(body) != 4 || string(body["code"]) != strconv.Quote(string(wantCode)) ||
				string(body["traceId"]) != strconv.Quote(envelope.Headers["X-Correlation-Id"]) || string(body["details"]) != "{}" {
				t.Error("error HTTP fuera del contrato")
			}
			mu.Lock()
			postedHash = ackPostHash(data)
			mu.Unlock()
			if mode == "revoked" || mode == "revocation-pending" {
				header, err := store.get(ctx, key(text(authority, "PK"), text(authority, "SK")))
				want := "REVOKED"
				if mode == "revocation-pending" {
					want = "REVOCATION_REQUESTED"
				}
				if err != nil || text(header, "ackRevocation") != want ||
					text(header, "ackRevocationID") != string(revocationID) ||
					(header["ackSendSlot"] != nil) != (mode == "revocation-pending") {
					t.Error("revocación sin estado transaccional esperado al recibir el POST")
				}
			}
			if simultaneousExpiry && strings.HasSuffix(mode, "-after-permit") || mode == "gateway-revoke-last-window" || mode == "gateway-disconnect" || mode == "gateway-expiry-after-permit" {
				if simultaneousExpiry {
					if err := verifyExpiryLink(); err != nil {
						t.Error(err)
					}
				}
				header, headerErr := store.get(ctx, ackGrantKey(grantRef))
				permit, permitErr := store.get(ctx, key(pk, "DELIVERY_ACK_PERMIT#"+runtimeID))
				if headerErr != nil || permitErr != nil || text(header, "ackSendSlot") == "" ||
					text(header, "ackSendSlot") != text(permit, "payload") {
					t.Error("el POST no conserva la reserva exacta del grant")
				}
			}
			before, err := store.get(ctx, acceptKey)
			if err != nil || len(before) != 0 {
				t.Error("aceptación antes de recibir 202")
			}
			if mode == "success" {
				other := requesthttp.AckIngress{Session: attempt.Session, Actor: attempt.Actor, Channel: attempt.Channel,
					Invocation: privacy.NewCorrelation().ID(), Generation: attempt.Generation}
				callCtx := WithAckPostExecution(ctx, 3*time.Second)
				_, err := store.PrepareAckPost(callCtx, identity.RequestID, concurrent, other, opaqueKey,
					requesthttp.AckCommand{DeliveryID: identity.DeliveryID, ResponseVersion: identity.ResponseVersion, Ordinals: []uint64{}}, privacy.NewCorrelation())
				if !errors.Is(err, privacy.Conflict) {
					t.Error("la invocación concurrente obtuvo el control")
				}
			}
			if mode == "success" || mode == "disconnect" || mode == "gateway-disconnect" {
				checkClose(privacy.Conflict)
			}
			if mode == "disconnect" || mode == "gateway-disconnect" {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
				return
			}
			if mode == "truncated" {
				w.Header().Set("Content-Length", "5")
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, "ok")
				return
			}
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})}}
	server.Start()
	defer server.Close()
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestDynamoAckBootstrapChild$")
	cmd.Env = append(os.Environ(), "AWS_LAMBDA_RUNTIME_API="+listener.Addr().String(),
		"IH_ACK_TEST_SCENARIO="+mode, "IH_ACK_TEST_TABLE="+table, "IH_ACK_TEST_TIME="+now.Format(time.RFC3339Nano),
		"IH_ACK_TEST_INGRESS="+string(encodedIngress), "IH_ACK_TEST_REVOCATION="+string(revocation),
		"IH_ACK_TEST_FUTURE_AUTHORITY="+string(futureAuthority))
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	var exit *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 1 || logs.Len() != 0 {
		t.Fatalf("salida del bootstrap %v, bytes de log %d", err, logs.Len())
	}
	earlyExpiry := (simultaneousExpiry || strings.HasPrefix(mode, "gateway-expiry-")) && !strings.HasSuffix(mode, "-after-permit")
	if earlyExpiry || mode == "gateway-wrong-resource" || mode == "gateway-wrong-session" || mode == "gateway-stale-generation" {
		mu.Lock()
		observed := strings.Join(calls, "\n")
		mu.Unlock()
		if observed != "GET "+next+"\nPOST "+response+"\nGET "+next {
			t.Fatalf("orden inesperado del Runtime API: %q", observed)
		}
		for _, primary := range []item{acceptKey, resultKey,
			key(pk, "DELIVERY_ACK_KEY#"+ackPostGeneration(identity)+"#"+ackPostHash([]byte(opaqueKey))),
			key(pk, "DELIVERY_ACK_POST#"+runtimeID), key(pk, "DELIVERY_ACK_PERMIT#"+runtimeID)} {
			row, err := store.get(ctx, primary)
			if err != nil || len(row) != 0 {
				t.Fatal("el rechazo dejó una escritura durable")
			}
		}
		aggregate, err := store.get(ctx, ackAggregateKey(pk, identity.ResponseVersion))
		if err != nil || len(aggregate) == 0 || unsigned(aggregate, "sequence") != 0 {
			t.Fatalf("el rechazo modificó la secuencia de auditoría: %v", err)
		}
		acquisition, err := store.get(ctx, key(pk, "DELIVERY_ACK_ACQUIRE#"+runtimeID))
		wantAcquired := strings.HasSuffix(mode, "-commit") || strings.HasSuffix(mode, "-reread")
		if err != nil || (len(acquisition) != 0) != wantAcquired {
			t.Fatalf("adquisición inesperada en %s: %v", mode, err)
		}
		controlRow, err := store.get(ctx, control)
		if err != nil || wantAcquired && text(controlRow, "payload") != text(acquisition, "payload") ||
			!wantAcquired && !initialAckControl(controlRow, identity) {
			t.Fatalf("estado del control inesperado en %s: %v", mode, err)
		}
		return
	}
	missingPermitProof := strings.HasPrefix(mode, "permit-lost-")
	commit := !missingPermitProof && mode != "disconnect" && mode != "gateway-disconnect" && mode != "truncated" && mode != "cas-error" && mode != "cas-absent"
	continued := commit && mode != "cas-inconsistent" && mode != "cas-inaccessible"
	mu.Lock()
	observed := strings.Join(calls, "\n")
	mu.Unlock()
	want := "GET " + next
	if !missingPermitProof {
		want += "\nPOST " + response
	}
	if continued {
		want += "\nGET " + next
	}
	if observed != want {
		t.Fatalf("orden inesperado del Runtime API: %q", observed)
	}
	row, err := store.get(ctx, acceptKey)
	if err != nil || (len(row) != 0) != commit {
		t.Fatal("comprobante durable inesperado")
	}
	if commit {
		var receipt ackAccepted
		mu.Lock()
		hash := postedHash
		mu.Unlock()
		if !decodeDeliveryPayload(text(row, "payload"), maxDeliveryPayload, &receipt) ||
			receipt.Decision.ResponseHash != hash || receipt.Decision.Posting.Invocation != attempt.Invocation || receipt.Decision.Posting.RuntimeInvocation != runtimeID ||
			receipt.TechnicalOnly != (wantStatus != http.StatusCreated || mode == "revocation-pending") {
			t.Fatal("comprobante discordante con la salida HTTP")
		}
		if strings.HasSuffix(mode, "-after-permit") {
			permitRow, permitErr := store.get(ctx, key(pk, "DELIVERY_ACK_PERMIT#"+runtimeID))
			sealRow, sealErr := store.get(ctx, key(pk, "DELIVERY_ACK_SUBSTITUTE#"+runtimeID))
			var permit, seal ackSendDecision
			if permitErr != nil || sealErr != nil ||
				!decodeDeliveryPayload(text(permitRow, "payload"), maxDeliveryPayload, &permit) ||
				!decodeDeliveryPayload(text(sealRow, "payload"), maxDeliveryPayload, &seal) ||
				permit.Class != "SUCCESS" || !permit.Permit || permit.ResponseHash != permit.Posting.ResponseHash ||
				seal != receipt.Decision || seal.Posting != permit.Posting || !seal.Permit ||
				seal.Class != "ERROR" || seal.Cause != wantCode || seal.ResponseHash == permit.ResponseHash {
				t.Fatal("la sustitución no selló el permiso de éxito original")
			}
		}
	}
	for _, primary := range []item{key("DELIVERY_SESSION", string(attempt.Session)), key(text(authority, "PK"), text(authority, "SK"))} {
		header, err := store.get(ctx, primary)
		if err != nil || (header["ackSendSlot"] == nil) != commit {
			t.Fatal("slot de envío inesperado")
		}
		if mode == "revocation-pending" && text(primary, "PK") == text(authority, "PK") && text(header, "ackRevocation") != "REVOKED" {
			t.Fatal("revocación en vuelo sin liquidar")
		}
	}
	if grantRef != "" {
		if mode == "gateway-disconnect" {
			if err := store.RevokeAckGatewayGrant(ctx, grantRef); !errors.Is(err, privacy.Conflict) {
				t.Fatalf("la revocación confirmó un envío incierto: %v", err)
			}
		} else if err := store.RevokeAckGatewayGrant(ctx, grantRef); err != nil {
			t.Fatalf("la revocación tras liquidar el envío falló: %v", err)
		}
		row, err := store.get(ctx, ackGrantKey(grantRef))
		var grant ackGatewayGrant
		if err != nil || !decodeDeliveryPayload(text(row, "payload"), maxDeliveryPayload, &grant) ||
			commit && (row["ackSendSlot"] != nil || grant.Status != "REVOKED") ||
			!commit && (row["ackSendSlot"] == nil || grant.Status != "ACTIVE") {
			t.Fatal("el grant no conserva el estado durable esperado")
		}
	}
	controlRow, err := store.get(ctx, control)
	if err != nil {
		t.Fatal(err)
	}
	var release ackReleasedControl
	released := decodeDeliveryPayload(text(controlRow, "payload"), maxDeliveryPayload, &release) && release.State == "AVAILABLE"
	switch mode {
	case "success":
		checkClose(nil)
	case "disconnect", "gateway-disconnect":
		checkClose(privacy.Conflict)
	}
	if released != commit {
		t.Fatal("estado durable del control inesperado")
	}
	permitRow, err := store.get(ctx, key(pk, "DELIVERY_ACK_PERMIT#"+runtimeID))
	if err != nil || (strings.HasSuffix(mode, "-before-permit") && len(permitRow) != 0) {
		t.Fatal("comprobante de permiso inesperado")
	}
	if missingPermitProof {
		raw := text(permitRow, "payload")
		var permit ackSendDecision
		if raw == "" || raw != text(controlRow, "payload") ||
			!decodeDeliveryPayload(raw, maxDeliveryPayload, &permit) || !permit.Permit ||
			permit.Class != "SUCCESS" || permit.Posting.RuntimeInvocation != runtimeID {
			t.Fatal("la prueba incompleta no conservó el permiso y control exactos")
		}
		for _, primary := range []item{key("DELIVERY_SESSION", string(attempt.Session)), key(text(authority, "PK"), text(authority, "SK"))} {
			header, err := store.get(ctx, primary)
			if err != nil || text(header, "ackSendSlot") != raw {
				t.Fatal("la prueba incompleta no conservó el slot exacto")
			}
		}
	}
	if !commit {
		// El segundo proceso solo observa un /next terminal, sobre la misma tabla.
		restarted := exec.CommandContext(ctx, binary, "-test.run=^TestDynamoAckBootstrapChild$")
		restarted.Env = cmd.Env
		restarted.Stdout, restarted.Stderr = &logs, &logs
		if err := restarted.Run(); !errors.As(err, &exit) || exit.ExitCode() != 1 || logs.Len() != 0 {
			t.Fatal("el reinicio no terminó limpiamente en cuarentena")
		}
		mu.Lock()
		restartedCalls := strings.Join(calls, "\n")
		mu.Unlock()
		after, err := store.get(ctx, control)
		if err != nil || restartedCalls != want+"\nGET "+next ||
			text(after, "payload") != text(controlRow, "payload") {
			t.Fatal("el reinicio modificó la ocupación o repitió el envío")
		}
	}

	result, err := store.get(ctx, resultKey)
	binding, bindErr := store.get(ctx, ackAggregateKey(pk, identity.ResponseVersion))
	if err != nil || len(result) == 0 || bindErr != nil || unsigned(binding, "sequence") != 1 {
		t.Fatal("el resultado de negocio o su evento se perdió o duplicó")
	}
	if mode == "success" {
		var stored ackPostResult
		if !decodeDeliveryPayload(text(result, "payload"), maxDeliveryPayload, &stored) {
			t.Fatal("resultado de acuse inválido")
		}
		var auth deliveryAckAuthorization
		attestation, err := store.get(ctx, key(pk, "DELIVERY_ACK_AUTH#"+string(attempt.Invocation)))
		if err != nil || !decodeDeliveryPayload(text(attestation, "payload"), maxDeliveryPayload, &auth) {
			t.Fatal("atestación original inválida")
		}
		auth.InvocationID, auth.EvidenceID = privacy.NewCorrelation().ID(), privacy.NewCorrelation().ID()
		put(t, deliveryRow(t, key(pk, "DELIVERY_ACK_AUTH#"+string(auth.InvocationID)), auth))
		const replayID = "00000000-0000-4000-8000-000000000002"
		replayCtx := WithAckPostExecution(ctx, 3*time.Second)
		var expected []byte
		var expectedMu sync.Mutex
		var posts atomic.Int32
		replayAccept := key(pk, "DELIVERY_ACK_ACCEPT#"+replayID)
		assertOccupied := func() {
			t.Helper()
			row, err := store.get(ctx, replayAccept)
			occupied, readErr := store.get(ctx, control)
			var decision ackSendDecision
			if err != nil || len(row) != 0 || readErr != nil ||
				!decodeDeliveryPayload(text(occupied, "payload"), maxDeliveryPayload, &decision) || !decision.Permit {
				t.Fatal("una prueba inválida modificó el control")
			}
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == next {
				w.Header().Set("Lambda-Runtime-Aws-Request-Id", replayID)
				return
			}
			posts.Add(1)
			body, err := io.ReadAll(r.Body)
			expectedMu.Lock()
			defer expectedMu.Unlock()
			if err != nil || r.Method != http.MethodPost || r.URL.Path != "/2018-06-01/runtime/invocation/"+replayID+"/response" ||
				!bytes.Equal(body, expected) {
				t.Error("el transporte cambió el sobre del replay")
			}
			w.WriteHeader(http.StatusAccepted)
		}))
		defer server.Close()
		runtimeAPI, err := ackruntime.New(server.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		readInvocation := func(api *ackruntime.Runtime) ackruntime.Invocation {
			t.Helper()
			resp, inv, err := api.Next(replayCtx)
			if err != nil || inv.ID() != replayID {
				t.Fatalf("no se obtuvo la invocación del replay: %v", err)
			}
			_ = resp.Body.Close()
			return inv
		}
		inv := readInvocation(runtimeAPI)
		foreignServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != next {
				t.Error("el permiso llegó al transporte del Runtime ajeno")
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Lambda-Runtime-Aws-Request-Id", replayID)
		}))
		defer foreignServer.Close()
		foreignAPI, err := ackruntime.New(foreignServer.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		foreignInv := readInvocation(foreignAPI)
		ingress := requesthttp.AckIngress{
			Session: attempt.Session, Actor: attempt.Actor, Channel: attempt.Channel, Generation: attempt.Generation,
			Invocation: auth.InvocationID,
		}
		var capability *AckPostCapability
		var correlation privacy.Correlation
		handler := requesthttp.NewPreparedAckPost(func(ctx context.Context, id privacy.Ref, ingress requesthttp.AckIngress,
			key string, command requesthttp.AckCommand, trace privacy.Correlation) error {
			correlation = trace
			var err error
			capability, err = store.PrepareAckPost(ctx, id, inv, ingress, key, command, trace)
			return err
		})
		invoke := func() error {
			body := fmt.Sprintf(`{"deliveryId":%q,"responseVersion":%d,"ordinals":[]}`, identity.DeliveryID, identity.ResponseVersion)
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			req.SetPathValue("id", string(identity.RequestID))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", opaqueKey)
			return handler(httptest.NewRecorder(), req.WithContext(requesthttp.WithAckIngress(replayCtx, ingress)))
		}
		original, err := store.get(ctx, acceptKey)
		var changed ackAccepted
		if err != nil || !decodeDeliveryPayload(text(original, "payload"), maxDeliveryPayload, &changed) {
			t.Fatal("comprobante original inválido")
		}
		changed.TechnicalOnly = !changed.TechnicalOnly
		for _, mutation := range []string{"changed", "deleted"} {
			t.Run("replay-receipt-"+mutation, func(t *testing.T) {
				mutated := false
				fault.commit = func(ctx context.Context, in *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
					for _, action := range in.TransactItems {
						if action.Update == nil || aws.ToString(action.Update.UpdateExpression) != "SET #field = :acquired" {
							continue
						}
						if mutation == "changed" {
							put(t, deliveryRow(t, acceptKey, changed))
						} else if _, err := fault.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(table), Key: acceptKey}); err != nil {
							t.Fatal(err)
						}
						mutated = true
					}
					return fault.Client.TransactWriteItems(ctx, in, options...)
				}
				defer func() {
					fault.commit = nil
					put(t, original)
				}()
				if err := invoke(); err != privacy.Conflict || capability != nil || !mutated || posts.Load() != 0 {
					t.Fatalf("replay con comprobante %s: %v", mutation, err)
				}
				encoded, err := requesthttp.EncodeAckError(correlation, privacy.Conflict)
				var denied struct {
					StatusCode int
					Headers    map[string]string
					Body       string
				}
				if err != nil || json.Unmarshal(encoded, &denied) != nil || denied.StatusCode != http.StatusConflict ||
					denied.Headers["Cache-Control"] != "no-store" || denied.Headers["X-Correlation-Id"] != string(correlation.ID()) ||
					!strings.Contains(denied.Body, `"code":"CONFLICT"`) || strings.Contains(denied.Body, "acknowledgedAt") || strings.Contains(denied.Body, string(identity.RequestID)) {
					t.Fatal("sobre HTTP de conflicto inválido")
				}
				after, err := store.get(ctx, control)
				if err != nil || text(after, "payload") != text(controlRow, "payload") {
					t.Fatal("el replay rechazado modificó el control disponible")
				}
				for _, prefix := range []string{"DELIVERY_ACK_ACQUIRE#", "DELIVERY_ACK_POST#", "DELIVERY_ACK_PERMIT#", "DELIVERY_ACK_ACCEPT#"} {
					row, err := store.get(ctx, key(pk, prefix+replayID))
					if err != nil || len(row) != 0 {
						t.Fatalf("el replay rechazado dejó un comprobante %s", prefix)
					}
				}
			})
		}
		err = invoke()
		var encodeErr error
		expectedMu.Lock()
		expected, encodeErr = requesthttp.EncodeAckCreated(stored.AcknowledgedAt, correlation)
		expectedMu.Unlock()
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		if err != nil || !bytes.Equal(capability.Envelope(), expected) {
			t.Fatal("el replay no conservó acknowledgedAt")
		}
		sessionKey := key("DELIVERY_SESSION", string(attempt.Session))
		authorityKey := key(text(authority, "PK"), text(authority, "SK"))
		prepared, err := store.get(replayCtx, control)
		if err != nil || text(prepared, "payload") == "" {
			t.Fatal("no se pudo leer la reserva preparada")
		}
		for _, wrong := range []ackruntime.Invocation{foreignInv, readInvocation(runtimeAPI)} {
			if _, err := capability.Authorize(replayCtx, wrong, sha256.Sum256(expected)); err != privacy.Unavailable {
				t.Fatal("la reserva aceptó una instancia ajena con el mismo ID")
			}
		}
		afterDenial, controlErr := store.get(replayCtx, control)
		permitRow, permitErr := store.get(replayCtx, key(pk, "DELIVERY_ACK_PERMIT#"+replayID))
		sessionRow, sessionErr := store.get(replayCtx, sessionKey)
		authorityRow, authorityErr := store.get(replayCtx, authorityKey)
		if controlErr != nil || text(afterDenial, "payload") != text(prepared, "payload") ||
			permitErr != nil || len(permitRow) != 0 ||
			sessionErr != nil || len(sessionRow) == 0 || sessionRow["ackSendSlot"] != nil ||
			authorityErr != nil || len(authorityRow) == 0 || authorityRow["ackSendSlot"] != nil {
			t.Fatal("la autorización ajena modificó la reserva, el permiso o los slots")
		}
		if _, err := capability.Authorize(replayCtx, ackruntime.Invocation{}, sha256.Sum256(expected)); err == nil {
			t.Fatal("el replay aceptó una invocación sin /next")
		}
		if _, err := capability.Authorize(replayCtx, inv, [32]byte{}); err == nil {
			t.Fatal("el replay autorizó un hash ajeno")
		}
		output, err := capability.Authorize(replayCtx, inv, sha256.Sum256(expected))
		if err != nil || !bytes.Equal(output.Envelope, expected) {
			t.Fatal("replay no autorizado")
		}
		if output.Finalize(replayCtx, ackruntime.Acceptance{}) == nil {
			t.Fatal("finalizó sin 202")
		}
		assertOccupied()

		if _, err := foreignAPI.Respond(replayCtx, output.Output, inv, output.Envelope); err == nil {
			t.Fatal("el Runtime ajeno pudo usar el mismo permiso")
		}
		if _, err := foreignAPI.Respond(replayCtx, output.Output, foreignInv, output.Envelope); err == nil {
			t.Fatal("el Runtime ajeno pudo adoptar el permiso con el mismo ID")
		}
		other := readInvocation(runtimeAPI)
		unrelated := other.Output(sha256.Sum256(output.Envelope), nil)
		foreign, err := runtimeAPI.Respond(replayCtx, unrelated, other, output.Envelope)
		if err != nil || output.Finalize(replayCtx, foreign) == nil {
			t.Fatal("aceptó una prueba ajena")
		}
		assertOccupied()
		proof, err := runtimeAPI.Respond(replayCtx, output.Output, inv, output.Envelope)
		if err != nil || output.Finalize(replayCtx, proof) != nil || output.Finalize(replayCtx, proof) == nil {
			t.Fatal("la prueba válida no liquidó exactamente una vez")
		}
		accepted, err := store.get(ctx, replayAccept)
		var receipt ackAccepted
		if err != nil || !decodeDeliveryPayload(text(accepted, "payload"), maxDeliveryPayload, &receipt) ||
			receipt.Decision.ResponseHash != ackPostHash(expected) || receipt.Decision.Posting.RuntimeInvocation != replayID {
			t.Fatal("comprobante de replay incorrecto")
		}

	}
}
