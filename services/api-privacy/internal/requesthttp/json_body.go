package requesthttp

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

const maxJSONBodyBytes = 4 << 10

func readJSONBody(w http.ResponseWriter, r *http.Request) ([]byte, privacy.Code) {
	contentTypes := r.Header.Values("Content-Type")
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if len(contentTypes) != 1 || err != nil || mediaType != "application/json" ||
		(params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		return nil, privacy.UnsupportedMedia
	}

	if r.ContentLength > maxJSONBodyBytes {
		return nil, privacy.TooLarge
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSONBodyBytes))
	var sizeError *http.MaxBytesError
	switch {
	case errors.As(err, &sizeError):
		return nil, privacy.TooLarge
	case err != nil || !utf8.Valid(body):
		return nil, privacy.Malformed
	default:
		return body, ""
	}
}
