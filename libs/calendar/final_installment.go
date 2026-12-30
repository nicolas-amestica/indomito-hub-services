package calendar

import (
	"errors"
	"time"
)

// FinalInstallment representa el último pago grupal pactado en un contrato manual.
type FinalInstallment struct {
	Amount  int64  `json:"amount" dynamodbav:"amount"`
	DueDate string `json:"dueDate" dynamodbav:"dueDate"`
}

// RegularAmount exige que las cuotas anteriores sean iguales y sumen el saldo exacto.
func (f FinalInstallment) RegularAmount(balance int64, count int) (int64, error) {
	if count < 2 || count > 120 || f.Amount <= 0 || f.Amount >= balance || (balance-f.Amount)%int64(count-1) != 0 {
		return 0, errors.New("cuota final incompatible con el saldo grupal")
	}
	return (balance - f.Amount) / int64(count-1), nil
}

func InstallmentDates(year, month, day, count int, final *FinalInstallment) ([]string, error) {
	dates, err := MonthlyDates(year, month, day, count)
	if err != nil || final == nil {
		return dates, err
	}
	if _, err := time.Parse(time.DateOnly, final.DueDate); err != nil || count < 2 || final.DueDate <= dates[count-2] {
		return nil, errors.New("el vencimiento final debe ser posterior a la penúltima cuota")
	}
	dates[count-1] = final.DueDate
	return dates, nil
}
