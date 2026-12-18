// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// In applying this license, CERN does not waive the privileges and immunities
// granted to it by virtue of its status as an Intergovernmental Organization
// or submit itself to any jurisdiction.

package ocmd

import (
	"bytes"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
)

const secretLogPlaceholder = "***"

// maskSharedSecrets masks the first JSON value and counts any bytes after it.
func maskSharedSecrets(body []byte) (string, int) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var payload any
	if err := dec.Decode(&payload); err != nil {
		return "[omitted]", 0
	}
	var mask func(any) any
	mask = func(value any) any {
		switch v := value.(type) {
		case map[string]any:
			for key, elem := range v {
				if strings.EqualFold(key, "sharedSecret") {
					v[key] = secretLogPlaceholder
				} else {
					v[key] = mask(elem)
				}
			}
		case []any:
			for i, elem := range v {
				v[i] = mask(elem)
			}
		case string:
			if u, err := url.Parse(v); err == nil && u.User != nil {
				return u.Redacted()
			}
		}
		return value
	}
	data, _ := json.Marshal(mask(payload))
	return string(data), len(body) - int(dec.InputOffset())
}

func newShareRequestSecrets(r *NewShareRequest) []string {
	if r == nil {
		return nil
	}
	seen := map[string]struct{}{}
	var secrets []string
	add := func(s string) {
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		secrets = append(secrets, s)
	}
	for _, p := range r.Protocols {
		switch v := p.(type) {
		case *WebDAV:
			add(v.SharedSecret)
		case *Webapp:
			add(v.SharedSecret)
		}
	}
	slices.SortFunc(secrets, func(a, b string) int {
		return len(b) - len(a)
	})
	return secrets
}

func maskNewShareSecrets(r *NewShareRequest, s string) string {
	return maskSecrets(newShareRequestSecrets(r), s)
}

func maskSecrets(secrets []string, s string) string {
	for _, secret := range secrets {
		s = strings.ReplaceAll(s, secret, secretLogPlaceholder)
		escaped, err := json.Marshal(secret)
		if err != nil || len(escaped) < 2 {
			continue
		}
		inner := string(escaped[1 : len(escaped)-1])
		if inner != secret {
			s = strings.ReplaceAll(s, inner, secretLogPlaceholder)
		}
	}
	return s
}
