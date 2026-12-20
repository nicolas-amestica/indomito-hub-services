package persistence

import (
	"context"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

type requestReadClient interface {
	TransactGetItems(context.Context, *dynamodb.TransactGetItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactGetItemsOutput, error)
}

// ReadRequest returns the minimal projection from a serializable DynamoDB
// snapshot. Trusted writers maintain READ_SESSION (actor, kind, version,
// expiresAt) and READ_PERMISSION (kind, version, expiresAt) rows, revoking
// access by removing the row or invalidating its version or expiration.
// Authority rows reuse the transition authority schema. A revocation or
// reassignment committed before the final snapshot is reflected in the read.
// Authorization is linearized at that snapshot, before HTTP response delivery.
func (d *DynamoDB) ReadRequest(ctx context.Context, id privacy.Ref, session domain.ReadSession) (domain.RequestView, error) {
	if err := session.CheckIdentity(); err != nil {
		return domain.RequestView{}, err
	}

	keys := []item{
		key("READ_SESSION#"+string(session.ID), "CURRENT"),
		key("ACTOR#"+string(session.Actor), "READ_PERMISSION"),
	}
	validID := validOpaqueRef(id)
	if validID {
		keys = append(keys, key("REQUEST#"+string(id), "CASE"))
	}
	rows, sample, err := d.readRequestSnapshot(ctx, session, keys)
	if err != nil {
		return domain.RequestView{}, err
	}
	if !validID {
		return domain.RequestView{}, privacy.Invalid
	}
	current := decodeCase(id, rows[2])
	if session.Kind == domain.ReadOperator {
		if current.AssignedTo != session.Actor {
			return domain.RequestView{}, privacy.NotFound
		}
	} else {
		scope := current.Scope
		if !validOpaqueRef(scope.Subject) || !validOpaqueRef(scope.Trip) {
			return domain.RequestView{}, privacy.NotFound
		}
		keys = append(keys, transitionAuthorityKey(domain.RequestSnapshot{Claimant: session.Actor, Scope: scope}))
		rows, sample, err = d.readRequestSnapshot(ctx, session, keys)
		if err != nil {
			return domain.RequestView{}, err
		}
		current = decodeCase(id, rows[2])
		if current.Scope != scope || len(rows[3]) == 0 {
			return domain.RequestView{}, privacy.NotFound
		}
		record, ok := decodeAuthority(text(rows[3], "payload"))
		if !ok {
			return domain.RequestView{}, privacy.NotFound
		}
		if err := current.CheckReadAuthority(session.Actor, record, sample.earliest, sample.latest); err != nil {
			return domain.RequestView{}, err
		}
	}
	if value, present := rows[2]["decision"]; present {
		// Ordinary transitions persist an empty string until a decision exists.
		// ReadView enforces the decision enum and its consistency with state.
		if _, ok := value.(*types.AttributeValueMemberS); !ok {
			return domain.RequestView{}, privacy.Unavailable
		}
	}
	return current.ReadView()
}

func (d *DynamoDB) readRequestSnapshot(ctx context.Context, session domain.ReadSession, keys []item) ([]item, transitionTimeSample, error) {
	client, ok := d.client.(requestReadClient)
	if !ok {
		return nil, transitionTimeSample{}, privacy.Unavailable
	}
	sample, err := d.sampleTransitionTime(ctx)
	if err != nil {
		return nil, sample, err
	}
	gets := make([]types.TransactGetItem, len(keys))
	for i, primary := range keys {
		gets[i].Get = &types.Get{TableName: d.table, Key: primary}
	}
	output, err := client.TransactGetItems(ctx, &dynamodb.TransactGetItemsInput{TransactItems: gets})
	if err != nil || ctx.Err() != nil || output == nil || len(output.Responses) != len(keys) {
		return nil, sample, privacy.Unavailable
	}
	sample.latest = sample.latest.Add(time.Since(sample.started))
	if sample.latest.Sub(sample.earliest) > maxTransitionTimeUncertainty {
		return nil, sample, privacy.Unavailable
	}
	rows := make([]item, len(keys))
	for i, response := range output.Responses {
		rows[i] = response.Item
	}
	credential := rows[0]
	if unsigned(credential, "version") != session.Version || text(credential, "actor") != string(session.Actor) {
		return nil, sample, privacy.Unauthorized
	}
	if !sample.latest.Before(readTime(credential, "expiresAt")) {
		return nil, sample, privacy.Unauthorized
	}
	if session.Kind != domain.ReadOperator && session.Kind != domain.ReadIndividual {
		return nil, sample, privacy.Forbidden
	}
	permission := rows[1]
	if text(credential, "kind") != string(session.Kind) ||
		unsigned(permission, "version") == 0 || text(permission, "kind") != string(session.Kind) {
		return nil, sample, privacy.Forbidden
	}
	if !sample.latest.Before(readTime(permission, "expiresAt")) {
		return nil, sample, privacy.Forbidden
	}
	return rows, sample, nil
}
