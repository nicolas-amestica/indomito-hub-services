package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
)

type readSnapshotClient struct {
	DynamoClient
	read   func(context.Context, *dynamodb.TransactGetItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactGetItemsOutput, error)
	before func()
}

func (c *readSnapshotClient) TransactGetItems(ctx context.Context, input *dynamodb.TransactGetItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactGetItemsOutput, error) {
	if c.before != nil {
		c.before()
	}
	return c.read(ctx, input, opts...)
}

func TestRequestReadContract(t *testing.T) {
	rows := make(map[[2]string]item)
	index := func(row item) [2]string { return [2]string{text(row, "PK"), text(row, "SK")} }
	client := &readSnapshotClient{
		read: func(_ context.Context, input *dynamodb.TransactGetItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactGetItemsOutput, error) {
			output := &dynamodb.TransactGetItemsOutput{}
			for _, get := range input.TransactItems {
				output.Responses = append(output.Responses, types.ItemResponse{Item: rows[index(get.Get.Key)]})
			}
			return output, nil
		},
	}
	checkRequestReadContract(t, context.Background(), client, "synthetic", func(row item) {
		rows[index(row)] = maps.Clone(row)
	})
}

func TestDynamoDBLocalRequestReadContract(t *testing.T) {
	ctx, dynamo, table := localDynamoTable(t)
	client := &readSnapshotClient{DynamoClient: dynamo, read: dynamo.TransactGetItems}
	checkRequestReadContract(t, ctx, client, table, func(row item) {
		t.Helper()
		if _, err := dynamo.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: row}); err != nil {
			t.Fatal(err)
		}
	})
}

func checkRequestReadContract(t *testing.T, ctx context.Context, client *readSnapshotClient, table string, put func(item)) {
	t.Helper()
	ref := func() privacy.Ref { return privacy.NewCorrelation().ID() }
	now := time.Date(2040, 1, 2, 3, 4, 5, 0, time.UTC)
	store, err := NewDynamoDBWithTransitionTime(client, table, func(context.Context) (time.Time, time.Time, error) {
		return now, now.Add(10 * time.Millisecond), nil
	})
	if err != nil {
		t.Fatal(err)
	}

	id, subject, trip := ref(), ref(), ref()
	operator := domain.ReadSession{Actor: ref(), ID: ref(), Version: 1, Kind: domain.ReadOperator}
	holder := domain.ReadSession{Actor: subject, ID: ref(), Version: 1, Kind: domain.ReadIndividual}
	representative := domain.ReadSession{Actor: ref(), ID: ref(), Version: 1, Kind: domain.ReadIndividual}
	scope := privacy.Scope{Subject: subject, Trip: trip}
	credential := func(s domain.ReadSession) item {
		row := key("READ_SESSION#"+string(s.ID), "CURRENT")
		row["actor"], row["kind"] = stringValue(string(s.Actor)), stringValue(string(s.Kind))
		row["version"], row["expiresAt"] = number(s.Version), timestamp(now.Add(time.Hour))
		return row
	}
	permission := func(s domain.ReadSession) item {
		row := key("ACTOR#"+string(s.Actor), "READ_PERMISSION")
		row["kind"], row["version"] = stringValue(string(s.Kind)), number(1)
		row["expiresAt"] = timestamp(now.Add(time.Hour))
		return row
	}
	for _, s := range []domain.ReadSession{operator, holder, representative} {
		put(credential(s))
		put(permission(s))
	}

	row := key("REQUEST#"+string(id), "CASE")
	row["subject"], row["trip"] = stringValue(string(subject)), stringValue(string(trip))
	row["assignedTo"], row["claimant"] = stringValue(string(operator.Actor)), stringValue(string(holder.Actor))
	row["right"], row["state"], row["version"] = stringValue("ACCESS"), stringValue("IN_REVIEW"), number(3)
	row["receivedAt"], row["updatedAt"] = timestamp(now.Add(-time.Hour)), timestamp(now)
	put(row)
	holderAuthority := privacy.AuthorityRecord{
		Actor: subject, Scope: scope, Kind: privacy.Self, Version: 1, Evidence: ref(),
		ValidFrom: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour), Rights: []privacy.Right{privacy.Access},
		Purposes: []privacy.Purpose{},
	}
	representativeAuthority := holderAuthority
	representativeAuthority.Actor, representativeAuthority.Kind = representative.Actor, privacy.LegalRepresentative
	writeAuthority := func(record privacy.AuthorityRecord) {
		authority := transitionAuthorityKey(domain.RequestSnapshot{Claimant: record.Actor, Scope: scope})
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		authority["payload"] = stringValue(string(data))
		put(authority)
	}
	writeAuthority(holderAuthority)
	writeAuthority(representativeAuthority)

	handler := requesthttp.NewReadHandler(store.ReadRequest)
	serve := func(id privacy.Ref, s domain.ReadSession) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/?id="+string(operator.ID), strings.NewReader(string(operator.Actor)))
		req.SetPathValue("id", string(id))
		req.Header.Set("Authorization", string(operator.ID))
		req.Header.Set("X-Correlation-Id", "untrusted")
		if s != (domain.ReadSession{}) {
			req = req.WithContext(requesthttp.WithReadSession(req.Context(), s))
		}
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if trace := res.Header().Get("X-Correlation-Id"); trace == "" || trace == "untrusted" ||
			res.Header().Get("Cache-Control") != "no-store" || res.Header().Get("Content-Type") != "application/json" {
			t.Fatal("unexpected HTTP response headers")
		}
		return res
	}
	for _, session := range []domain.ReadSession{operator, holder, representative} {
		res := serve(id, session)
		want := map[string]any{
			"id": string(id), "right": "ACCESS", "state": "IN_REVIEW", "version": float64(3),
			"receivedAt": now.Add(-time.Hour).Format(time.RFC3339), "updatedAt": now.Format(time.RFC3339),
		}
		var fields map[string]any
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &fields) != nil || !reflect.DeepEqual(fields, want) {
			t.Fatal("unexpected RequestView projection")
		}
	}

	const normalizedTrace = "server-trace"
	checkError := func(id privacy.Ref, s domain.ReadSession, code privacy.Code, status int) string {
		t.Helper()
		res := serve(id, s)
		trace := res.Header().Get("X-Correlation-Id")
		var envelope map[string]json.RawMessage
		if res.Code != status ||
			json.Unmarshal(res.Body.Bytes(), &envelope) != nil || len(envelope) != 4 ||
			string(envelope["code"]) != `"`+string(code)+`"` || len(envelope["message"]) <= 2 ||
			string(envelope["details"]) != "{}" || string(envelope["traceId"]) != `"`+trace+`"` {
			t.Fatalf("unexpected HTTP error contract for %s: status %d, expected %d", code, res.Code, status)
		}
		return strings.ReplaceAll(res.Body.String(), trace, normalizedTrace)
	}

	missing := ref()
	checkError(id, domain.ReadSession{}, privacy.Unauthorized, http.StatusUnauthorized)
	incompatible := holder
	incompatible.Kind = "NEUTRAL"
	put(credential(incompatible))
	checkError(missing, incompatible, privacy.Forbidden, http.StatusForbidden)
	outdated := incompatible
	outdated.Version++
	checkError(missing, outdated, privacy.Unauthorized, http.StatusUnauthorized)
	expired := credential(incompatible)
	expired["expiresAt"] = timestamp(now)
	put(expired)
	checkError(missing, incompatible, privacy.Unauthorized, http.StatusUnauthorized)
	revoked := credential(incompatible)
	revoked["version"] = number(0)
	put(revoked)
	checkError(missing, incompatible, privacy.Unauthorized, http.StatusUnauthorized)
	incompatible.ID = ref()
	checkError(missing, incompatible, privacy.Unauthorized, http.StatusUnauthorized)
	put(credential(holder))
	wrongVersion := holder
	wrongVersion.Version++
	checkError(missing, wrongVersion, privacy.Unauthorized, http.StatusUnauthorized)
	checkError("invalid", holder, privacy.Invalid, http.StatusBadRequest)
	absent := checkError(missing, representative, privacy.NotFound, http.StatusNotFound)
	wantAbsent := `{"code":"RESOURCE_NOT_FOUND","message":"Recurso no encontrado","details":{},"traceId":"` + normalizedTrace + `"}` + "\n"
	if absent != wantAbsent {
		t.Fatal("unexpected generic HTTP 404 body")
	}

	for _, field := range []string{"subject", "trip"} {
		crossed := maps.Clone(row)
		crossed[field] = stringValue(string(ref()))
		put(crossed)
		if got := checkError(id, representative, privacy.NotFound, http.StatusNotFound); got != absent {
			t.Fatal("crossed scope and absence must have the same HTTP body")
		}
	}
	put(row)
	authorityKey := transitionAuthorityKey(domain.RequestSnapshot{Claimant: representative.Actor, Scope: scope})
	for _, value := range []types.AttributeValue{nil, number(1), stringValue("{"), stringValue("{}")} {
		invalid := maps.Clone(authorityKey)
		if value != nil {
			invalid["payload"] = value
		}
		put(invalid)
		if got := checkError(id, representative, privacy.NotFound, http.StatusNotFound); got != absent {
			t.Fatal("invalid authority and absence must have the same HTTP body")
		}
	}
	canonical, err := json.Marshal(representativeAuthority)
	if err != nil {
		t.Fatal(err)
	}
	malformed := malformedAuthorityPayloads(string(canonical))
	if malformed["escaped duplicate"] == malformed["duplicate revocation"] ||
		!strings.Contains(malformed["escaped duplicate"], "\x5cu0052evoked") {
		t.Fatal("escaped fixture must use a distinct Unicode-escaped key")
	}
	for name, payload := range malformed {
		t.Run(name, func(t *testing.T) {
			invalid := maps.Clone(authorityKey)
			invalid["payload"] = stringValue(payload)
			put(invalid)
			if got := checkError(id, representative, privacy.NotFound, http.StatusNotFound); got != absent {
				t.Fatal("malformed and absent authority must have the same HTTP body")
			}
		})
	}
	writeAuthority(representativeAuthority)
	read := client.read
	client.read = func(ctx context.Context, input *dynamodb.TransactGetItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactGetItemsOutput, error) {
		if len(input.TransactItems) == 4 {
			return nil, errors.New("synthetic transport failure")
		}
		return read(ctx, input, opts...)
	}
	checkError(id, representative, privacy.Unavailable, http.StatusServiceUnavailable)
	client.read = read

	// Commit a competing change after the discovery snapshot and before
	// the authoritative DynamoDB transaction.
	for _, change := range []struct {
		name   string
		write  func()
		code   privacy.Code
		status int
	}{
		{"scope", func() {
			moved := maps.Clone(row)
			moved["trip"] = stringValue(string(ref()))
			put(moved)
		}, privacy.NotFound, http.StatusNotFound},
		{"authority", func() {
			revoked := representativeAuthority
			revoked.Revoked = true
			writeAuthority(revoked)
		}, privacy.NotFound, http.StatusNotFound},
		{"permission", func() {
			revoked := permission(representative)
			revoked["version"] = number(0)
			put(revoked)
		}, privacy.Forbidden, http.StatusForbidden},
		{"session", func() {
			revoked := credential(representative)
			revoked["version"] = number(2)
			put(revoked)
		}, privacy.Unauthorized, http.StatusUnauthorized},
	} {
		calls := 0
		client.before = func() {
			calls++
			if calls == 2 {
				change.write()
			}
		}

		checkError(id, representative, change.code, change.status)
		if calls != 2 {
			t.Fatalf("%s: expected two snapshots", change.name)
		}
		client.before = nil
		put(row)
		put(credential(representative))
		put(permission(representative))
		writeAuthority(representativeAuthority)
	}
	reassigned := maps.Clone(row)
	reassigned["assignedTo"] = stringValue(string(ref()))
	client.before = func() { put(reassigned) }
	checkError(id, operator, privacy.NotFound, http.StatusNotFound)
	client.before = nil

	for field, value := range (item{
		"decision": number(1), "state": stringValue("UNKNOWN"), "right": stringValue("UNKNOWN"),
		"version": number(0), "receivedAt": stringValue("invalid"), "updatedAt": timestamp(now.Add(-2 * time.Hour)),
	}) {
		corrupt := maps.Clone(row)
		corrupt[field] = value
		put(corrupt)
		checkError(id, operator, privacy.Unavailable, http.StatusServiceUnavailable)
	}
	put(row)
	for _, tc := range []struct {
		state    privacy.RequestState
		decision domain.Decision
		valid    bool
	}{
		{privacy.InReview, "", true},
		{privacy.InReview, domain.Refused, false},
		{privacy.Responded, "", false},
		{privacy.Responded, "UNKNOWN", false},
		{privacy.Responded, domain.Refused, true},
		{privacy.Closed, domain.Partial, true},
	} {
		withDecision := maps.Clone(row)
		withDecision["state"], withDecision["decision"] = stringValue(string(tc.state)), stringValue(string(tc.decision))
		put(withDecision)
		if !tc.valid {
			checkError(id, operator, privacy.Unavailable, http.StatusServiceUnavailable)
			continue
		}
		res := serve(id, operator)
		var fields map[string]json.RawMessage
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &fields) != nil ||
			string(fields["state"]) != `"`+string(tc.state)+`"` {
			t.Fatalf("unexpected HTTP response for state %s", tc.state)
		}
		if value, present := fields["decision"]; present != (tc.decision != "") ||
			(present && string(value) != `"`+string(tc.decision)+`"`) {
			t.Fatal("unexpected decision in RequestView JSON")
		}
	}
	put(row)
	expiring := representativeAuthority
	expiring.ExpiresAt = now.Add(5 * time.Millisecond)
	writeAuthority(expiring)
	checkError(id, representative, privacy.NotFound, http.StatusNotFound)
}

func malformedAuthorityPayloads(canonical string) map[string]string {
	return map[string]string{
		"duplicate revocation":   strings.Replace(canonical, `"Revoked":false`, `"Revoked":true,"Revoked":false`, 1),
		"revocation alias":       strings.Replace(canonical, `"Revoked":false`, `"Revoked":true,"revoked":false`, 1),
		"scope duplicate":        strings.Replace(canonical, `"Scope":{"Subject":`, `"Scope":{"Subject":"synthetic","Subject":`, 1),
		"scope alias":            strings.Replace(canonical, `"Trip":`, `"trip":`, 1),
		"scope unknown":          strings.Replace(canonical, `"Scope":{`, `"Scope":{"Unknown":false,`, 1),
		"scope null":             strings.Replace(canonical, `"Scope":{`, `"Scope":null,"Unexpected":{`, 1),
		"missing revocation":     strings.Replace(canonical, `"Revoked":false,`, "", 1),
		"null revocation":        strings.Replace(canonical, `"Revoked":false`, `"Revoked":null`, 1),
		"null right":             strings.Replace(canonical, `"Rights":[`, `"Rights":[null,`, 1),
		"escaped duplicate":      strings.Replace(canonical, `"Revoked":false`, `"Revoked":true,"\u0052evoked":false`, 1),
		"missing purposes":       strings.Replace(canonical, `,"Purposes":[]`, ``, 1),
		"null rights":            strings.Replace(canonical, `"Rights":["ACCESS"]`, `"Rights":null`, 1),
		"invalid mixed rights":   strings.Replace(canonical, `"Rights":[`, `"Rights":["INVALID",`, 1),
		"duplicate rights":       strings.Replace(canonical, `"Rights":[`, `"Rights":["ACCESS",`, 1),
		"null purposes":          strings.Replace(canonical, `"Purposes":[]`, `"Purposes":null`, 1),
		"null purpose":           strings.Replace(canonical, `"Purposes":[]`, `"Purposes":[null]`, 1),
		"invalid mixed purposes": strings.Replace(canonical, `"Purposes":[]`, `"Purposes":["OPTIONAL_PHOTO","INVALID"]`, 1),
		"duplicate purposes":     strings.Replace(canonical, `"Purposes":[]`, `"Purposes":["OPTIONAL_PHOTO","OPTIONAL_PHOTO"]`, 1),
		"unknown field":          `{"Unknown":false,` + canonical[1:],
		"trailing value":         canonical + " {}",
		"trailing garbage":       canonical + " xyz",
	}
}
