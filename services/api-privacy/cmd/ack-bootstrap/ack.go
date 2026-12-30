package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/ackruntime"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/persistence"
)

const ackRoute = persistence.AckRoute

// newPrivateAckPreparation composes trusted Gateway ingress with the durable output flow.
func newPrivateAckPreparation(store *persistence.DynamoDB, margin time.Duration) prepareResponse {
	if store == nil {
		return nil
	}
	return newAckPreparation(store, store.ResolveAckGateway, margin)
}

// The resolver must independently attest session, actor, channel and generation.
// The runtime request ID always comes from /next.
type resolveAckIngress func(context.Context, string, events.APIGatewayV2HTTPRequest) (requesthttp.AckIngress, error)

func newAckPreparation(store *persistence.DynamoDB, resolve resolveAckIngress, margin time.Duration) prepareResponse {
	if store == nil || resolve == nil || margin <= 0 {
		return nil
	}
	return func(ctx context.Context, inv invocation) (result preparedResponse, failure error) {
		started := false
		defer func() {
			if recover() != nil {
				result, failure = preparedResponse{}, errRuntime
				if started {
					failure = errAckOutputOccupied
				}
			}
		}()
		var event events.APIGatewayV2HTTPRequest
		if json.Unmarshal(inv.event, &event) != nil || event.Version != "2.0" ||
			event.RouteKey != ackRoute || event.RequestContext.HTTP.Method != http.MethodPost {
			return ackHTTPError(privacy.Malformed)
		}
		ingress, err := resolve(ctx, inv.runtime.ID(), event)
		if err != nil {
			return ackHTTPError(err)
		}
		body := []byte(event.Body)
		if event.IsBase64Encoded {
			body, err = base64.StdEncoding.DecodeString(event.Body)
			if err != nil {
				return ackHTTPError(privacy.Malformed)
			}
		}
		ctx = persistence.WithAckPostExecution(requesthttp.WithAckIngress(ctx, ingress), margin)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/", bytes.NewReader(body))
		if err != nil {
			return ackHTTPError(privacy.Malformed)
		}
		req.SetPathValue("id", event.PathParameters["id"])
		for name, value := range event.Headers {
			req.Header.Add(name, value)
		}
		var capability *persistence.AckPostCapability
		handler := requesthttp.NewPreparedAckPost(func(ctx context.Context, id privacy.Ref, ingress requesthttp.AckIngress,
			key string, command requesthttp.AckCommand, correlation privacy.Correlation) error {
			started = true
			var err error
			capability, err = store.PrepareAckPost(ctx, id, inv.runtime, ingress, key, command, correlation)
			return err
		})
		err = handler(httptest.NewRecorder(), req)
		if capability == nil && errors.Is(err, persistence.ErrAckPostOccupied) {
			return preparedResponse{}, errAckOutputOccupied
		}
		if capability == nil {
			if err != nil {
				return ackHTTPError(err)
			}
			return preparedResponse{}, errRuntime
		}
		return preparedResponse{envelope: capability.Envelope(), authorize: func(ctx context.Context, inv ackruntime.Invocation, hash [32]byte) (authorizedResponse, error) {
			return capability.Authorize(ctx, inv, hash)
		}}, nil
	}
}

func ackHTTPError(err error) (preparedResponse, error) {
	var code privacy.Code
	if !errors.As(err, &code) {
		code = privacy.Unavailable
	}
	output, err := requesthttp.EncodeAckError(privacy.NewCorrelation(), code)
	if err != nil {
		return preparedResponse{}, errRuntime
	}
	return preparedResponse{envelope: output, authorize: func(_ context.Context, inv ackruntime.Invocation, _ [32]byte) (authorizedResponse, error) {
		return authorizedResponse{Envelope: output, Output: inv.Output(sha256.Sum256(output), nil), Finalize: func(context.Context, acceptance) error { return nil }}, nil
	}}, nil
}
