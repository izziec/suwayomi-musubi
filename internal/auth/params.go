package auth

import (
	"errors"
	"net/url"
)

var errRepeatedParameter = errors.New("repeated parameter")

// singleValues flattens query or form values, rejecting any parameter given
// more than once so that every reader sees the same value.
func singleValues(values url.Values) (map[string]string, error) {
	out := make(map[string]string, len(values))
	for k, v := range values {
		if len(v) != 1 {
			return nil, errRepeatedParameter
		}
		out[k] = v[0]
	}
	return out, nil
}
