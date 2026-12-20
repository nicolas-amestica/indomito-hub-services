package domain

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/mail"
	"strings"

	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

// IntakeInput is the public intake command. Its contact is a declaration.
type IntakeInput struct {
	Right          privacy.Right
	ContactChannel string
	ContactValue   string
}

// DecodeIntake validates the exact public JSON fields and the single key header.
// The caller supplies a size-limited body and applies ingress controls.
func DecodeIntake(body io.Reader, keys []string) (IntakeInput, error) {
	if len(keys) != 1 || !validKey(keys[0]) {
		return IntakeInput{}, privacy.Invalid
	}
	decoder := json.NewDecoder(body)
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return IntakeInput{}, privacy.Malformed
	}
	fields := make(map[string]string, 3)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return IntakeInput{}, privacy.Malformed
		}
		name, ok := token.(string)
		if !ok {
			return IntakeInput{}, privacy.Malformed
		}
		switch name {
		case "right", "contactChannel", "contactValue":
		default:
			return IntakeInput{}, privacy.Invalid
		}
		if _, duplicate := fields[name]; duplicate {
			return IntakeInput{}, privacy.Invalid
		}
		var value *string
		if err := decoder.Decode(&value); err != nil || value == nil {
			return IntakeInput{}, privacy.Invalid
		}
		fields[name] = *value
	}
	if _, err := decoder.Token(); err != nil {
		return IntakeInput{}, privacy.Malformed
	}
	if _, err := decoder.Token(); err != io.EOF {
		return IntakeInput{}, privacy.Malformed
	}
	input := IntakeInput{privacy.Right(fields["right"]), fields["contactChannel"], fields["contactValue"]}
	return normalize(input)
}

func normalize(input IntakeInput) (IntakeInput, error) {
	address := input.ContactValue
	if !input.Right.Valid() || input.ContactChannel != "EMAIL" || len(address) > 254 {
		return IntakeInput{}, privacy.Invalid
	}
	parsed, err := mail.ParseAddress(address)
	if err != nil || parsed.Name != "" || parsed.Address != address {
		return IntakeInput{}, privacy.Invalid
	}
	domainStart := strings.LastIndexByte(address, '@') + 1
	input.ContactValue = address[:domainStart] + strings.ToLower(address[domainStart:])
	return input, nil
}

// Receipt contains the initial aggregate, private declared contact and outbox event.
type Receipt struct {
	ID             privacy.Ref
	Request        privacy.RequestVersion
	ContactChannel string
	ContactValue   string
	Deadline       Deadline
	EventID        privacy.Ref
	Event          privacy.Event
}

// Intake admits commands after the caller completes ingress checks.
type Intake struct {
	store     Store
	clock     Clock
	deadlines DeadlineSource
	secret    []byte
	report    func(privacy.Ref, privacy.Code)
}

// NewIntake requires a stable private fingerprint key and a safe incident sink.
func NewIntake(store Store, clock Clock, deadlines DeadlineSource, secret []byte, report func(privacy.Ref, privacy.Code)) (*Intake, error) {
	if store == nil || clock == nil || deadlines == nil || len(secret) < 32 || report == nil {
		return nil, privacy.Invalid
	}
	return &Intake{store, clock, deadlines, append([]byte(nil), secret...), report}, nil
}

// Submit exposes only validation errors. Persistence and clock failures are
// reported internally by correlation with no input or SDK error attached.
func (i *Intake) Submit(ctx context.Context, input IntakeInput, key string, correlation privacy.Correlation) error {
	input, err := normalize(input)
	if err != nil || !validKey(key) || correlation.ID() == "" {
		return privacy.Invalid
	}
	if err := i.admit(ctx, input, key, correlation); err != nil {
		i.report(correlation.ID(), privacy.Unavailable)
	}
	return nil
}

func (i *Intake) admit(ctx context.Context, input IntakeInput, key string, correlation privacy.Correlation) error {
	versioned := strings.HasPrefix(key, "v1_")
	issued, canonical := keyTime(key)
	if versioned && !canonical {
		return nil
	}
	now, err := i.clock()
	if err != nil || now.IsZero() {
		return privacy.Unavailable
	}
	if versioned && issued.After(now) {
		return nil
	}
	keyID := KeyID(sha256.Sum256([]byte(key)))
	existing, err := i.store.Read(ctx, keyID, versioned)
	if err != nil || existing != nil || !versioned || !admissible(issued, now) {
		return err
	}

	fingerprint := hmac.New(sha256.New, i.secret)
	fingerprint.Write([]byte("public-intake:v1\x00" + string(input.Right) + "\x00" + input.ContactChannel + "\x00" + input.ContactValue))
	var digest [sha256.Size]byte
	copy(digest[:], fingerprint.Sum(nil))

	// Check time again at the reservation boundary, after the consistent reads.
	reservedAt, err := i.clock()
	if err != nil || reservedAt.Before(now) {
		return privacy.Unavailable
	}
	if !admissible(issued, reservedAt) {
		return nil
	}
	reservation := Reservation{keyID, digest, privacy.Ref(ulid.Make().String()), reservedAt.UTC()}
	id, eventID := privacy.Ref(ulid.Make().String()), privacy.Ref(ulid.Make().String())
	event, err := privacy.NewAnonymousRequestEvent(eventID, id, correlation, 1,
		privacy.DomainPrivacy, privacy.Success, reservation.FirstSeen)
	if err != nil {
		return err
	}
	receipt := Receipt{
		ID:             id,
		Request:        privacy.RequestVersion{Right: input.Right, State: privacy.Received, Version: 1, ReceivedAt: reservation.FirstSeen},
		ContactChannel: input.ContactChannel,
		ContactValue:   input.ContactValue,
		Deadline:       CalculateDeadline(reservation.FirstSeen, i.deadlines(input.Right, reservation.FirstSeen)),
		EventID:        eventID,
		Event:          event,
	}
	if store, ok := i.store.(DurableIntakeStore); ok {
		err := store.Admit(ctx, reservation, receipt, correlation)
		if err == privacy.Conflict {
			return nil
		}
		return err
	}
	if err := i.store.Reserve(ctx, reservation); err != nil {
		if err == privacy.Conflict {
			return nil
		}
		return err
	}
	return i.store.Commit(ctx, reservation, receipt)
}

// WriteIntakeReceipt writes the uniform public acknowledgment after input and
// ingress checks pass. Correlation must come from the trusted ingress.
func WriteIntakeReceipt(w http.ResponseWriter, correlation privacy.Correlation) error {
	if correlation.ID() == "" {
		return privacy.Invalid
	}
	headers := w.Header()
	headers.Set("Content-Type", "application/json")
	headers.Set("Cache-Control", "no-store")
	headers.Set("X-Correlation-Id", string(correlation.ID()))
	headers.Del("Location")
	headers.Del("Retry-After")
	w.WriteHeader(http.StatusAccepted)
	_, err := io.WriteString(w, `{"status":"RECEIVED"}`)
	return err
}
