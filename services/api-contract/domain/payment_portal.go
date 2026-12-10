package domain

// PaymentPortal conserva las instrucciones emitidas en el PDF aprobado, no el estado de los pagos.
type PaymentPortal struct {
	ContractID string `json:"contractId,omitempty" dynamodbav:"contractId,omitempty"`
	URL        string `json:"url" dynamodbav:"url"`
	TripCode   string `json:"tripCode" dynamodbav:"tripCode"`
}
