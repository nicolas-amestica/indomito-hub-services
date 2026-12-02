package collection

import (
	"fmt"
	"testing"
)

func TestMergedTaxPagesResumeAtLastDeliveredKey(t *testing.T) {
	var queues [2][]record
	for n := 45; n > 0; n-- {
		id := fmt.Sprintf("%02d", n)
		i := n % 2
		queues[i] = append(queues[i], record{SK: id, TaxRequest: &TaxDocumentRequest{RequestID: id}})
	}
	var positions [2]taxQueuePosition
	expected := 45
	for _, size := range []int{20, 20, 5} {
		var batches [2]taxQueueBatch
		for i, rows := range queues {
			for _, row := range rows {
				if positions[i].After == "" || row.SK < positions[i].After {
					batches[i].rows = append(batches[i].rows, row)
				}
			}
		}
		page := mergeTaxQueueBatches(batches, &positions)
		if len(page.Items) != size {
			t.Fatalf("filas: %d", len(page.Items))
		}
		for _, item := range page.Items {
			if item.RequestID != fmt.Sprintf("%02d", expected) {
				t.Fatalf("orden inesperado: %s", item.RequestID)
			}
			expected--
		}
	}
	if !positions[0].Done || !positions[1].Done {
		t.Fatal("ambas colas deben terminar")
	}
}
