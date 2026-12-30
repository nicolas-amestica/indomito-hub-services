package persistence

import (
	"context"
	"crypto/rand"
	"errors"
	"reflect"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/ackruntime"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
)

// Solo se admite el control inicial. Una liberación futura requiere su propio comprobante.
type ackInitialControl struct {
	deliveryIdentity
	State         string
	ControlNumber uint64
}

type ackPostFlow struct {
	grant         privacy.Ref
	grantSnapshot string
	grantUntil    time.Time
	grantGuard    *types.ConditionCheck
	acquired      bool
	number        uint64
	invocation    ackruntime.Invocation
	uncertain     bool
	prepared      *AckPostCapability
	check         func([]types.TransactWriteItem, transitionTimeSample, time.Time, time.Time) error
}

func (flow *ackPostFlow) deadline(sample transitionTimeSample, sessionExpiry, authorityExpiry time.Time, budget time.Duration) (time.Time, error) {
	deadline, err := ackPostDeadline(sample, sessionExpiry, authorityExpiry, budget)
	if err != nil || flow == nil {
		return deadline, err
	}
	return ackGrantDeadline(sample, deadline, flow.grantUntil, budget)
}

func (flow *ackPostFlow) writeDeadline(sample transitionTimeSample, sessionExpiry, authorityExpiry time.Time, budget time.Duration) (time.Time, error) {
	deadline, err := flow.deadline(sample, sessionExpiry, authorityExpiry, budget)
	if errors.Is(err, privacy.Unauthorized) || (flow != nil && !flow.grantUntil.IsZero() &&
		!sample.latest.Before(flow.grantUntil) && errors.Is(err, privacy.NotFound)) {
		// El vencimiento se observó antes de enviar la escritura. Puede salir
		// el rechazo sin liquidar ni transferir un control ya adquirido.
		flow.uncertain = false
	}
	return deadline, err
}

// PrepareAckPost adquiere el control inicial y confirma la preparación interna del acuse.
func (d *DynamoDB) PrepareAckPost(ctx context.Context, request privacy.Ref, inv ackruntime.Invocation, ingress requesthttp.AckIngress,
	opaqueKey string, cmd requesthttp.AckCommand, correlation privacy.Correlation) (*AckPostCapability, error) {
	if !validOpaqueRef(ingress.Invocation) ||
		inv.ID() == "" {
		return nil, privacy.Unauthorized
	}
	id, err := ulid.New(0, rand.Reader)
	if err != nil || id == (ulid.ULID{}) {
		return nil, privacy.Unavailable
	}
	attempt := requesthttp.AckAttempt{
		Session: ingress.Session, Actor: ingress.Actor, Channel: ingress.Channel,
		Fence: privacy.Ref(id.String()), Invocation: ingress.Invocation, Generation: ingress.Generation,
	}
	if ingress.Grant != "" && ingress.Invocation != AckInvocationRef(inv.ID()) {
		return nil, privacy.Unauthorized
	}
	flow := &ackPostFlow{invocation: inv, grant: ingress.Grant, grantSnapshot: ingress.GrantSnapshot}
	err = d.reserveAckPost(ctx, request, attempt, opaqueKey, cmd, correlation, false, flow)
	if errors.Is(err, errAckPostCondition) {
		err = d.reserveAckPost(ctx, request, attempt, opaqueKey, cmd, correlation, true, flow)
	}
	if err != nil && flow.uncertain {
		err = errors.Join(ErrAckPostOccupied, err)
	}
	return flow.prepared, err
}

func initialAckControl(row item, identity deliveryIdentity) bool {
	var available ackInitialControl
	return decodeDeliveryPayload(text(row, "payload"), maxDeliveryPayload, &available) &&
		available == (ackInitialControl{identity, "AVAILABLE", 0})
}

func minAckDeadline(deadline time.Time, bounds ...time.Time) time.Time {
	for _, bound := range bounds {
		if bound.Before(deadline) {
			deadline = bound
		}
	}
	return deadline
}

func (d *DynamoDB) acquireAckControl(ctx context.Context, controlKey, control item, owner ackPostOwner,
	acquired string, guards []types.TransactWriteItem, deadline time.Time) error {
	acquireCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if acquireCtx.Err() != nil {
		return privacy.Conflict
	}
	actions := make([]types.TransactWriteItem, 0, len(guards)+2)
	actions = append(actions, guards...)
	guard := d.transitionGuard(controlKey, "payload", control["payload"]).ConditionCheck
	guard.ExpressionAttributeValues[":acquired"] = stringValue(acquired)
	receiptKey := key(text(controlKey, "PK"), "DELIVERY_ACK_ACQUIRE#"+string(owner.RuntimeInvocation))
	receipt := key(text(receiptKey, "PK"), text(receiptKey, "SK"))
	receipt["payload"] = stringValue(acquired)
	actions = append(actions, types.TransactWriteItem{Update: &types.Update{
		TableName: guard.TableName, Key: controlKey, ConditionExpression: guard.ConditionExpression,
		ExpressionAttributeNames: guard.ExpressionAttributeNames, ExpressionAttributeValues: guard.ExpressionAttributeValues,
		UpdateExpression: aws.String("SET #field = :acquired"),
	}}, d.put(receipt))
	_, err := d.client.TransactWriteItems(acquireCtx, &dynamodb.TransactWriteItemsInput{
		ClientRequestToken: aws.String(string(owner.Fence)), TransactItems: actions,
	}, func(options *dynamodb.Options) { options.Retryer = aws.NopRetryer{} })
	var cancelled *types.TransactionCanceledException
	if errors.As(err, &cancelled) {
		for _, reason := range cancelled.CancellationReasons {
			switch aws.ToString(reason.Code) {
			case "ConditionalCheckFailed", "TransactionConflict":
				return errAckPostCondition
			}
		}
		return privacy.Unavailable
	}
	// Una respuesta exitosa tampoco sustituye la prueba de propiedad actual.
	if err := d.confirmAckPosting(acquireCtx, controlKey, receiptKey, acquired); err != nil {
		return err
	}
	if acquireCtx.Err() != nil {
		return privacy.Unavailable
	}
	return nil
}

func (d *DynamoDB) verifyAckPrepared(ctx context.Context, pk string, attempt requesthttp.AckAttempt,
	opaqueKey string, cmd requesthttp.AckCommand, correlation privacy.Correlation,
	result ackPostResult, guards []types.TransactWriteItem, controlKey, reservationKey item, raw string, budget time.Duration, checkTime func() error, lastSample *transitionTimeSample, flow *ackPostFlow, authKey item, delivery privateDelivery, authorityFrom, authorityUntil time.Time) error {
	proof, err := d.readAckProof(ctx, controlKey, reservationKey)
	var posting ackPosting
	if err != nil || !decodeDeliveryPayload(proof, maxDeliveryPayload, &posting) {
		return privacy.Unavailable
	}
	resultKey := key(pk, "DELIVERY_ACK_RESULT#"+ackPostGeneration(result.deliveryIdentity))
	row, err := d.get(ctx, resultKey)
	if err != nil {
		return err
	}
	var stored ackPostResult
	if !decodeDeliveryPayload(text(row, "payload"), maxDeliveryPayload, &stored) || stored.deliveryIdentity != result.deliveryIdentity || stored.Status != result.Status ||
		stored.Evidence != result.Evidence || stored.Event != result.Event || !stored.AcknowledgedAt.Equal(result.AcknowledgedAt) {
		return privacy.Unavailable
	}
	envelope, err := requesthttp.EncodeAckCreated(stored.AcknowledgedAt, correlation)
	if err != nil || ackPostHash(envelope) != posting.ResponseHash || proof != raw {
		return privacy.Unavailable
	}
	err = d.reserveAckPost(ctx, result.RequestID, attempt, opaqueKey, cmd, correlation, false, &ackPostFlow{
		invocation: flow.invocation, grant: flow.grant, grantSnapshot: flow.grantSnapshot,
		check: func(current []types.TransactWriteItem, sample transitionTimeSample, sessionExpiry, authorityExpiry time.Time) error {
			if !reflect.DeepEqual(guards, current) {
				return privacy.Conflict
			}
			if _, err := flow.deadline(sample, sessionExpiry, authorityExpiry, budget); err != nil {
				return err
			}
			// Los predicados exactos se evalúan juntos, sin modificar filas.
			// Las lecturas separadas solo sirven para validar y clasificar errores.
			current = append(current,
				d.transitionGuard(resultKey, "payload", row["payload"]),
				d.transitionGuard(controlKey, "payload", stringValue(raw)),
				d.transitionGuard(reservationKey, "payload", stringValue(raw)),
			)
			_, err := d.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: current},
				func(options *dynamodb.Options) { options.Retryer = aws.NopRetryer{} })
			if err != nil {
				var cancelled *types.TransactionCanceledException
				if errors.As(err, &cancelled) {
					for i, reason := range cancelled.CancellationReasons {
						if aws.ToString(reason.Code) == "ConditionalCheckFailed" {
							if i < len(guards) {
								return errAckPostCondition
							}
							return privacy.Unavailable
						}
					}
				}
				return privacy.Unavailable
			}
			return checkTime()
		},
	})
	if err == nil || errors.Is(err, errAckPostCondition) || errors.Is(err, privacy.Conflict) ||
		errors.Is(err, privacy.TokenExpired) || errors.Is(err, privacy.Unauthorized) ||
		errors.Is(err, privacy.Forbidden) || errors.Is(err, privacy.NotFound) {
		flow.prepared = &AckPostCapability{state: &ackSend{
			store: d, invocation: flow.invocation, posting: posting, raw: raw, envelope: envelope, correlation: correlation,
			control: controlKey, reservation: reservationKey, guards: guards, resultGuard: d.transitionGuard(resultKey, "payload", row["payload"]),
			grantGuard: flow.grantGuard, grantUntil: flow.grantUntil, authority: authKey, delivery: delivery, budget: budget, lastSample: *lastSample, authorityFrom: authorityFrom, authorityUntil: authorityUntil, preparedDenial: err != nil,
		}}
	}
	return err
}
