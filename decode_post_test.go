package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func decodePostRun(method, body string) (*httptest.ResponseRecorder, claimRequest, bool) {
	req := httptest.NewRequest(method, "/api/consensus", strings.NewReader(body))
	rec := httptest.NewRecorder()
	var got claimRequest
	ok := decodePOST(rec, req, &got)
	return rec, got, ok
}

func decodePostErr(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var m map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("error body is not JSON: %q", rec.Body.String())
	}
	return m["error"]
}

func TestDecodePOSTRejectsNonPost(t *testing.T) {
	rec, _, ok := decodePostRun(http.MethodGet, "")
	if ok || rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("ok=%v code=%d, want false/405", ok, rec.Code)
	}
	if got := decodePostErr(t, rec); got != "use POST" {
		t.Fatalf("error = %q", got)
	}
}

func TestDecodePOSTAcceptsOneObject(t *testing.T) {
	rec, got, ok := decodePostRun(http.MethodPost, `{"claim":"x","limit":3}`)
	if !ok || rec.Code != http.StatusOK {
		t.Fatalf("ok=%v code=%d, want true/200", ok, rec.Code)
	}
	if got.Claim != "x" || got.Limit != 3 {
		t.Fatalf("decoded %+v", got)
	}
}

func TestDecodePOSTAcceptsTrailingWhitespace(t *testing.T) {
	_, _, ok := decodePostRun(http.MethodPost, `{"claim":"x"}`+" \n\t\n")
	if !ok {
		t.Fatal("trailing whitespace must be accepted")
	}
}

func TestDecodePOSTRejectsTrailingGarbage(t *testing.T) {
	rec, _, ok := decodePostRun(http.MethodPost, `{"claim":"x"} garbage`)
	if ok || rec.Code != http.StatusBadRequest {
		t.Fatalf("ok=%v code=%d, want false/400", ok, rec.Code)
	}
	if got := decodePostErr(t, rec); !strings.HasPrefix(got, "invalid JSON body") {
		t.Fatalf("error = %q", got)
	}
}

func TestDecodePOSTRejectsSecondValue(t *testing.T) {
	rec, _, ok := decodePostRun(http.MethodPost, `{"claim":"x"}{"claim":"y"}`)
	if ok || rec.Code != http.StatusBadRequest {
		t.Fatalf("ok=%v code=%d, want false/400", ok, rec.Code)
	}
	if got := decodePostErr(t, rec); !strings.Contains(got, "unexpected data after the request object") {
		t.Fatalf("error = %q", got)
	}
}

func TestDecodePOSTRejectsMalformed(t *testing.T) {
	rec, _, ok := decodePostRun(http.MethodPost, `{not json`)
	if ok || rec.Code != http.StatusBadRequest {
		t.Fatalf("ok=%v code=%d, want false/400", ok, rec.Code)
	}
	if got := decodePostErr(t, rec); !strings.HasPrefix(got, "invalid JSON body") {
		t.Fatalf("error = %q", got)
	}
}

func TestDecodePOSTTooLargeIs413(t *testing.T) {
	rec, _, ok := decodePostRun(http.MethodPost, `{"claim":"`+strings.Repeat("a", 1<<20)+`"}`)
	if ok || rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("ok=%v code=%d, want false/413", ok, rec.Code)
	}
	if got := decodePostErr(t, rec); got != "request body too large" {
		t.Fatalf("error = %q", got)
	}
}

func TestDecodePOSTTooLargeAfterValueIs413(t *testing.T) {
	rec, _, ok := decodePostRun(http.MethodPost, `{"claim":"x"}`+strings.Repeat(" ", 1<<20))
	if ok || rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("ok=%v code=%d, want false/413", ok, rec.Code)
	}
}
