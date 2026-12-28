package repoadd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/setupapp"
)

// Reader is a doctor.Reader over a person's chuck-setup sign-in, for Build
// and doctor. It only ever GETs.
func Reader(w Writer) doctor.Reader { return reader{w} }

type reader struct{ w Writer }

func (r reader) Get(ctx context.Context, path string) ([]byte, error) {
	var raw json.RawMessage
	err := r.w.Do(ctx, http.MethodGet, path, nil, &raw)
	var ae *setupapp.APIError
	if errors.As(err, &ae) {
		status := ae.Status
		// GitHub answers some rate limits with 403, which would otherwise
		// read as something the sign-in may not see.
		if status == http.StatusForbidden && strings.Contains(strings.ToLower(ae.Message), "rate limit") {
			status = http.StatusTooManyRequests
		}
		return nil, &doctor.StatusError{Status: status, Path: path}
	}
	return raw, err
}
