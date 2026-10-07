/*
Copyright 2026.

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

package steam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// MethodUpToDateCheck is ISteamApps/UpToDateCheck: does Steam still accept a server version?
const MethodUpToDateCheck = "UpToDateCheck"

// VersionStatus is the answer of UpToDateCheck.
type VersionStatus struct {
	UpToDate bool
	// RequiredVersion is the version Steam requires when UpToDate is false, e.g. "1.41.8.9" (from
	// the answer's message; Steam's numeric required_version, e.g. 14189, if the message has none).
	RequiredVersion string
	// Message is Steam's message, e.g. "Server version required: 1.41.8.9".
	Message string
}

// VersionChecker asks ISteamApps/UpToDateCheck whether Steam still accepts a game server version
// (spec §6.4). The method needs no Web API key, so the checker never has one: it can run without the
// token pool, and the key cannot leak through it. It is safe for concurrent use.
type VersionChecker struct {
	base *url.URL
	http *http.Client
}

// NewVersionChecker returns a checker against baseURL (DefaultBaseURL if empty). Nil hc means a
// client with DefaultTimeout.
func NewVersionChecker(baseURL string, hc *http.Client) (*VersionChecker, error) {
	raw := baseURL
	if raw == "" {
		raw = DefaultBaseURL
	}
	base, err := url.Parse(raw)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, fmt.Errorf("steam: invalid base URL %q", raw)
	}
	if hc == nil {
		hc = &http.Client{Timeout: DefaultTimeout}
	}
	return &VersionChecker{base: base, http: hc}, nil
}

// dottedVersion finds "1.41.8.9" in Steam's message.
var dottedVersion = regexp.MustCompile(`[0-9]+(?:\.[0-9]+)+`)

// UpToDateCheck asks Steam whether version (a GameBuild's reportedVersion) is the current one for
// appID. Errors are *Error; they are not counted in spawnpoint_steam_api_errors_total, which is the
// token pool's (an offline LAN must not alert through the version check).
func (c *VersionChecker) UpToDateCheck(ctx context.Context, appID int32, version string) (VersionStatus, error) {
	fail := func(code int, msg string) (VersionStatus, error) {
		return VersionStatus{}, &Error{Method: MethodUpToDateCheck, StatusCode: code, Msg: msg}
	}
	u := c.base.JoinPath("ISteamApps", MethodUpToDateCheck, "v1/")
	u.RawQuery = url.Values{"appid": {strconv.Itoa(int(appID))}, "version": {version}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fail(0, err.Error())
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		return fail(0, err.Error())
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return fail(resp.StatusCode, "reading the answer: "+err.Error())
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fail(resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	var out struct {
		Response *struct {
			Success         bool   `json:"success"`
			UpToDate        bool   `json:"up_to_date"`
			RequiredVersion int64  `json:"required_version"`
			Message         string `json:"message"`
			Error           string `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Response == nil {
		return fail(resp.StatusCode, "malformed JSON answer")
	}
	r := out.Response
	if !r.Success {
		return fail(resp.StatusCode, "Steam refused the check: "+strings.TrimSpace(r.Error+" "+r.Message))
	}
	st := VersionStatus{UpToDate: r.UpToDate, Message: r.Message}
	if !r.UpToDate {
		st.RequiredVersion = dottedVersion.FindString(r.Message)
		if st.RequiredVersion == "" && r.RequiredVersion > 0 {
			st.RequiredVersion = strconv.FormatInt(r.RequiredVersion, 10)
		}
	}
	return st, nil
}
