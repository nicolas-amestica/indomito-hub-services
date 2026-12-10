package collection

import (
	"context"
	"errors"
	"strings"
	"time"

	"ind-hub-api-gox-sls-pri-gh/libs/lambdautil"
	"ind-hub-api-gox-sls-pri-gh/libs/paymentaccess"
	"ind-hub-api-gox-sls-pri-gh/libs/shared/apperr"
	domain "ind-hub-api-gox-sls-pri-gh/services/api-payment/domain/collection"

	"github.com/aws/aws-lambda-go/events"
	"github.com/oklog/ulid/v2"
)

type groupLookupRequest struct {
	ContractID string `json:"contractId"`
	TripCode   string `json:"tripCode"`
}

// ResolveGroup resolves the single group account using the full contract ULID and regular trip access code.
func (a PublicApp) ResolveGroup(ctx context.Context, contractID, code string) (domain.Account, string, int64, error) {
	parsed, err := ulid.ParseStrict(strings.TrimSpace(contractID))
	if err != nil || parsed.String() != strings.TrimSpace(contractID) {
		return domain.Account{}, "", 0, ErrNotFound
	}
	codeKey, err := paymentaccess.CodeKey(a.LookupSecret, code)
	if err != nil {
		return domain.Account{}, "", 0, ErrNotFound
	}
	codeRow, err := a.Accounts.read(ctx, codeKey, "META")
	if err != nil || codeRow.Status != "RESERVED_APPROVED" || codeRow.TripID != contractID {
		return domain.Account{}, "", 0, ErrNotFound
	}
	account, err := a.Accounts.GetAccount(ctx, contractID)
	if err != nil || account.TripID != contractID || account.PaymentMode != domain.PaymentModeGroup {
		return domain.Account{}, "", 0, ErrNotFound
	}
	return account, codeKey, codeRow.CodeVersion, nil
}

// HandleGroupLookup exposes an isolated lookup contract and never accepts RUT or master codes.
func (a PublicApp) HandleGroupLookup(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	if req.RequestContext.HTTP.Method != "POST" {
		return groupLookupFailure(req, apperr.CodeForbidden)
	}
	ip, err := networkIdentity(req.RequestContext.HTTP.SourceIP)
	if err != nil || a.consumeAttempt(ctx, "group-lookup-ip:v1", ip, 10, time.Now().UTC()) != nil {
		return groupLookupFailure(req, apperr.CodeForbidden)
	}
	var body groupLookupRequest
	if len(req.Body) > 1024 || decodeAdmin(req, &body) != nil || len(body.TripCode) > 64 {
		return groupLookupFailure(req, apperr.CodeResourceNotFound)
	}
	identity := strings.TrimSpace(body.ContractID) + ":" + strings.ToUpper(strings.TrimSpace(body.TripCode))
	if a.consumeAttempt(ctx, "group-lookup-pair:v1", identity, 5, time.Now().UTC()) != nil {
		return groupLookupFailure(req, apperr.CodeForbidden)
	}
	account, codeKey, codeVersion, err := a.ResolveGroup(ctx, body.ContractID, body.TripCode)
	if err != nil {
		return groupLookupFailure(req, apperr.CodeResourceNotFound)
	}
	view := publicAccountView(account, a.CheckoutEnabled, a.RecaptchaSiteKey)
	if a.SessionSecret != "" {
		session, sessionErr := issueGroupSession(a.SessionSecret, account.ID, account.TripID, body.ContractID, codeKey, codeVersion, time.Now().UTC())
		if sessionErr != nil {
			return groupLookupFailure(req, apperr.CodeUpstreamServiceError)
		}
		view.Session = &session
	}
	return lambdautil.SuccessResponseWithHeaders(200, view, map[string]string{"cache-control": "no-store", "referrer-policy": "no-referrer"})
}

func groupLookupFailure(req events.APIGatewayV2HTTPRequest, code string) (events.APIGatewayV2HTTPResponse, error) {
	response, err := lambdautil.ErrorResponse(req, apperr.New(code, "No fue posible consultar la cuenta grupal. Verifique los datos o intente más tarde."))
	if response.Headers == nil {
		response.Headers = map[string]string{}
	}
	response.Headers["cache-control"] = "no-store"
	response.Headers["referrer-policy"] = "no-referrer"
	return response, err
}

// GroupLookupHandler loads secure dependencies and resolves group accounts only.
func GroupLookupHandler(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := getPublicApp(ctx)
	if err != nil {
		response, responseErr := groupLookupFailure(req, apperr.CodeUpstreamServiceError)
		return response, errors.Join(responseErr, err)
	}
	return app.HandleGroupLookup(ctx, req)
}
