package functions

import (
	"testing"
	"time"
)

// regressionRow builds a deterministic receipt row for byte-level render regression tests.
func regressionRow(eventType string, version int64, mutate func(*receiptRow)) receiptRow {
	row := receiptRow{ReceiptID: testReceiptID, DocumentVersion: version, Event: &financialEvent{Type: eventType, AccountID: testReceiptID, TripID: testReceiptID, Amount: 150000, InstallmentNumber: 2, EffectiveDate: "2026-10-01", RecordedAt: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)}}
	if mutate != nil {
		mutate(&row)
	}
	return row
}

// TestRenderRegressionExistingReceiptsAreByteStable pins the SHA-256 of the PDFs rendered for
// existing bank, Khipu and group receipts so that new receipt kinds cannot alter them.
func TestRenderRegressionExistingReceiptsAreByteStable(t *testing.T) {
	t.Setenv("APP_STAGE", "prd")
	t.Setenv("RECEIPT_VERIFICATION_URL", "https://pagos.dev.girasindomito.cl/verificar-comprobante")
	cases := []struct {
		name string
		row  receiptRow
		want string
	}{
		{"bank deposit v4", regressionRow("DEPOSIT_RECEIVED", 4, nil), "b3efa7d5774cf023cfcc28fd735a1921d3fd50473c8190e21a34310969724ca1"},
		{"khipu payment v4", regressionRow("PAYMENT_RECEIVED", 4, nil), "fb2d10a115dd457052d3d6f35f1994ddb147e54cf172fbd59eb4eed8f8f6e3ed"},
		{"khipu payment v3", regressionRow("PAYMENT_RECEIVED", 3, func(r *receiptRow) { r.PassengerName, r.PassengerDocument = "Ana Prueba", "12.345.678-5" }), "981ff053fb9bca5e52bcdfb21f01a6598f10f84acc63c8d1dc205fdac8eb752a"},
		{"group deposit v4", regressionRow("GROUP_DEPOSIT_RECEIVED", 4, func(r *receiptRow) { r.Event.AccountID = "" }), "379c81c22d3efc7332b69675c7de2d9bb5565b027dd0443beb7f347592e9b902"},
		{"group account payment v4", regressionRow("PAYMENT_RECEIVED", 4, func(r *receiptRow) {
			r.Event.PaymentMode, r.Event.InstitutionName, r.Event.Course, r.Event.Season = "GROUP", "Colegio Indómito", "4 medio A", "Temporada 2027"
		}), "da76a5af7c3bce179a49e833fb9df33731c677ebb53f5e19bca319f67b0d797d"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model, err := buildReceiptModel(tc.row)
			if err != nil {
				t.Fatal(err)
			}
			document, err := renderReceipt(model)
			if err != nil {
				t.Fatal(err)
			}
			if document.SHA256 != tc.want {
				t.Fatalf("sha256=%s want=%s", document.SHA256, tc.want)
			}
		})
	}
}
