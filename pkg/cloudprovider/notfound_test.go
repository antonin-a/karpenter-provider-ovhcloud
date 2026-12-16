/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ovhcloud

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/ovh/go-ovh/ovh"
)

func TestIsNotFoundErrReadsTheHTTPCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"a 404, wrapped", fmt.Errorf("getting pool: %w", &ovh.APIError{Code: http.StatusNotFound, Message: "gone"}), true},
		{"a 400 whose message says not found", &ovh.APIError{Code: http.StatusBadRequest, Message: "flavor not found in region"}, false},
		{"a 403 whose query id holds 404", &ovh.APIError{Code: http.StatusForbidden, Message: "no", QueryID: "EU.ext-4.404abc"}, false},
		{"an error that isn't the API's", errors.New("dial tcp: lookup eu.api.ovh.com: no such host, 404"), false},
		{"no error", nil, false},
	} {
		if got := isNotFoundErr(tc.err); got != tc.want {
			t.Errorf("%s: isNotFoundErr = %v, want %v", tc.name, got, tc.want)
		}
	}
}
