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

// Command tokensmoke holds the DEV-ONLY fake Steam Web API of hack/kind-token-smoke.sh. It is not
// part of the Spawnpoint image.
//
//	tokensmoke fake-steam --listen 127.0.0.1:18092 --key-file key
//	    The stateful IGameServersService fake of internal/steam/steamtest, plus GET /_fake/accounts:
//	    the accounts as JSON with the SHA-256 of each token instead of the token.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/steam/steamtest"
)

type account struct {
	SteamID     string `json:"steamid"`
	AppID       int32  `json:"appid"`
	Memo        string `json:"memo"`
	Deleted     bool   `json:"deleted"`
	Expired     bool   `json:"expired"`
	TokenSHA256 string `json:"tokenSha256,omitempty"`
}

func main() {
	if len(os.Args) < 2 || os.Args[1] != "fake-steam" {
		fmt.Fprintln(os.Stderr, "usage: tokensmoke fake-steam --listen addr --key-file file")
		os.Exit(2)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:0", "listen address")
	keyFile := fs.String("key-file", "", "file with the Web API key the fake accepts")
	_ = fs.Parse(os.Args[2:])
	key, err := os.ReadFile(*keyFile)
	if err != nil {
		log.Fatal(err)
	}
	fake := steamtest.New(strings.TrimSpace(string(key)))
	mux := http.NewServeMux()
	mux.Handle("/IGameServersService/", fake.Handler())
	mux.HandleFunc("GET /_fake/accounts", func(w http.ResponseWriter, _ *http.Request) {
		accounts := fake.Accounts()
		out := make([]account, 0, len(accounts))
		for _, a := range accounts {
			acc := account{SteamID: a.SteamID, AppID: a.AppID, Memo: a.Memo, Deleted: a.Deleted, Expired: a.Expired}
			if a.Token != "" {
				sum := sha256.Sum256([]byte(a.Token))
				acc.TokenSHA256 = hex.EncodeToString(sum[:])
			}
			out = append(out, acc)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("POST /_fake/expire", func(w http.ResponseWriter, r *http.Request) {
		fake.Expire(r.URL.Query().Get("steamid"))
		w.WriteHeader(http.StatusNoContent)
	})
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("fake Steam Web API on http://%s", *listen)
	log.Fatal(srv.ListenAndServe())
}
