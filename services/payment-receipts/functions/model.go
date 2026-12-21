// Package functions procesa de forma idempotente los comprobantes pendientes.
package functions

import "time"

type financialEvent struct {
	Type              string    `dynamodbav:"Type"`
	AccountID         string    `dynamodbav:"AccountID"`
	TripID            string    `dynamodbav:"TripID"`
	PaymentMode       string    `dynamodbav:"PaymentMode"`
	InstitutionName   string    `dynamodbav:"InstitutionName"`
	Course            string    `dynamodbav:"Course"`
	Season            string    `dynamodbav:"Season"`
	InstallmentID     string    `dynamodbav:"InstallmentID"`
	InstallmentNumber int       `dynamodbav:"InstallmentNumber"`
	Amount            int64     `dynamodbav:"Amount"`
	EffectiveDate     string    `dynamodbav:"EffectiveDate"`
	RecordedAt        time.Time `dynamodbav:"RecordedAt"`
	// Reference is the provider or ledger reference; the "cash:" prefix marks a cash payment.
	Reference string           `dynamodbav:"Reference"`
	Entries   []financialEntry `dynamodbav:"Entries"`
}

// financialEntry is one ledger line of a financial event (debits positive, credits negative).
type financialEntry struct {
	Account string `dynamodbav:"Account"`
	Amount  int64  `dynamodbav:"Amount"`
}

type receiptRow struct {
	PK                string `dynamodbav:"pk"`
	SK                string `dynamodbav:"sk"`
	ReceiptID         string `dynamodbav:"receiptId"`
	DeliveryID        string `dynamodbav:"deliveryId"`
	ReceiptEmail      string `dynamodbav:"receiptEmail"`
	Status            string `dynamodbav:"status"`
	DeliveryMode      string `dynamodbav:"deliveryMode"`
	DeliveryAttempts  int64  `dynamodbav:"deliveryAttempts"`
	LeaseOwner        string `dynamodbav:"leaseOwner"`
	DocumentKey       string `dynamodbav:"documentKey"`
	DocumentSHA256    string `dynamodbav:"documentSha256"`
	DocumentVersion   int64  `dynamodbav:"documentVersion"`
	PassengerName     string `dynamodbav:"passengerName"`
	PassengerDocument string `dynamodbav:"passengerDocument"`
	// Voided is set on the RECEIPT#id/META row when the underlying payment was voided.
	Voided bool            `dynamodbav:"voided"`
	Event  *financialEvent `dynamodbav:"event"`
}

type receiptModel struct {
	ID, AccountID, TripID, EffectiveDate, PassengerName, PassengerDocument string
	PaymentMode, InstitutionName, Course, Season                           string
	VerificationURL                                                        string
	InstallmentNumber                                                      int
	Amount                                                                 int64
	RecordedAt                                                             time.Time
	Review, Deposit, GroupDeposit, Cash                                    bool
	Version                                                                int64
}

type renderedDocument struct {
	Bytes  []byte
	SHA256 string
	Key    string
}

type job struct {
	PK, SK, ReceiptID, DeliveryID string
}

const (
	statusSent           = "SENT"
	statusDocumentReady  = "DOCUMENT_READY"
	statusDeliveryFailed = "DELIVERY_FAILED"
	// statusVoided is the terminal job result for a voided receipt: nothing is sent and the job does not fail.
	statusVoided = "VOIDED"
)
