package collection

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	domain "ind-hub-api-gox-sls-pri-gh/services/api-payment/domain/collection"
	"ind-hub-api-gox-sls-pri-gh/services/api-payment/providers"
)

type pendingPaymentDeleter interface {
	DeletePendingPayment(context.Context, string) error
}

func (s Service) expiredOpenCheckout(ctx context.Context, attemptID, paymentID string, now time.Time) (domain.Attempt, domain.Account, error) {
	pk := "ATTEMPT#" + attemptID
	row, err := s.read(ctx, pk, "META")
	if err != nil || row.Attempt == nil {
		return domain.Attempt{}, domain.Account{}, domain.ErrConflict
	}
	attempt := *row.Attempt
	checkout, err := s.read(ctx, pk, "CHECKOUT")
	if err != nil || checkout.Checkout == nil || checkout.AccountID != attempt.AccountID ||
		checkout.Checkout.PaymentID != paymentID || checkout.Checkout.ExpiresAt.IsZero() ||
		now.Before(checkout.Checkout.ExpiresAt.Add(reconciliationReviewAfter)) {
		return domain.Attempt{}, domain.Account{}, domain.ErrConflict
	}
	account, err := s.GetAccount(ctx, attempt.AccountID)
	if err != nil || account.OpenAttemptID != attemptID || account.RequiresPaymentReview() {
		return domain.Attempt{}, domain.Account{}, domain.ErrConflict
	}
	for _, sk := range []string{"OUTCOME", "RESOLUTION", "DELETE_REQUEST"} {
		if _, err = s.read(ctx, pk, sk); !errors.Is(err, ErrNotFound) {
			return domain.Attempt{}, domain.Account{}, domain.ErrConflict
		}
	}
	if _, err = s.read(ctx, khipuNotificationKey(paymentID), "META"); !errors.Is(err, ErrNotFound) {
		return domain.Attempt{}, domain.Account{}, domain.ErrConflict
	}
	return attempt, account, nil
}

func pendingExpiredForDeletion(payment providers.VerifiedPayment, amount int64, now time.Time) bool {
	actual, err := providers.ConfirmedCLPAmount(payment.Amount)
	return err == nil && actual == amount && payment.Status == "pending" && payment.StatusDetail == "pending" &&
		payment.ConciliationDate.IsZero() && !payment.ExpiresDate.IsZero() &&
		!now.Before(payment.ExpiresDate.Add(reconciliationReviewAfter))
}

func (s Service) deleteExpiredCheckout(ctx context.Context, inspector PaymentInspector, deleter pendingPaymentDeleter, attemptID, paymentID string, audit domain.Audit, now time.Time) error {
	attempt, account, err := s.expiredOpenCheckout(ctx, attemptID, paymentID, now)
	if err != nil {
		return err
	}
	payment, err := inspector.InspectPayment(ctx, paymentID, attemptID)
	if err != nil {
		return err
	}
	if !pendingExpiredForDeletion(payment, attempt.Amount, now) {
		return domain.ErrConflict
	}

	pk := "ATTEMPT#" + attemptID
	// Una única solicitud durable. Una respuesta ambigua se resuelve consultando
	// Khipu y revisando la auditoría, sin repetir automáticamente la eliminación.
	claim, err := s.put(record{PK: pk, SK: "DELETE_REQUEST", AttemptID: attemptID, AccountID: account.ID,
		ProviderPaymentID: paymentID, DeletionAudit: &audit}, "attribute_not_exists(pk)", nil)
	if err != nil {
		return err
	}
	writes := []types.TransactWriteItem{claim, {ConditionCheck: &types.ConditionCheck{
		TableName: &s.Table, Key: key("ACCOUNT#"+account.ID, "META"), ConditionExpression: aws.String("#version = :version"),
		ExpressionAttributeNames:  map[string]string{"#version": "version"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":version": &types.AttributeValueMemberN{Value: strconv.FormatInt(account.Version, 10)}},
	}}}
	for _, sk := range []string{"OUTCOME", "RESOLUTION"} {
		writes = append(writes, types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
			TableName: &s.Table, Key: key(pk, sk), ConditionExpression: aws.String("attribute_not_exists(pk)"),
		}})
	}
	writes = append(writes, types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
		TableName: &s.Table, Key: key(khipuNotificationKey(paymentID), "META"), ConditionExpression: aws.String("attribute_not_exists(pk)"),
	}})
	if _, err = s.DB.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: writes}); err != nil {
		return err
	}

	// Khipu vuelve a aplicar su regla de estado pendiente al ejecutar DELETE.
	return deleter.DeletePendingPayment(ctx, paymentID)
}
