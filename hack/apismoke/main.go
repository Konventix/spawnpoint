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

// Command apismoke holds the DEV-ONLY helpers of hack/kind-api-smoke.sh. It is not part of the
// Spawnpoint image.
//
//	apismoke fake-issuer --listen 127.0.0.1:9100
//	    A fake OIDC issuer (discovery, JWKS, and /token?scope=...&ttl=... minting tokens without
//	    any client authentication). Its issuer URL is http://<listen>, or --issuer-url when it runs
//	    behind a Service (hack/kind-deploy.sh).
//	apismoke webhook-receiver --listen 127.0.0.1:9101 --secret-file s --out events.jsonl [--fail-first 1]
//	    A webhook endpoint like Konventix: it verifies X-Spawnpoint-Signature over the raw body
//	    (401 if wrong), answers the first --fail-first requests with 503, and appends every
//	    accepted event as one JSON line to --out.
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/oidctest"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/notify"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: apismoke fake-issuer|webhook-receiver [flags]")
		os.Exit(2)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:0", "listen address")
	secretFile := fs.String("secret-file", "", "webhook-receiver: file with the HMAC secret")
	out := fs.String("out", "", "webhook-receiver: file to append accepted events to")
	failFirst := fs.Int("fail-first", 0, "webhook-receiver: answer the first N requests with 503")
	issuerURL := fs.String("issuer-url", "", "fake-issuer: issuer URL (default http://<listen>)")
	_ = fs.Parse(os.Args[2:])

	var handler http.Handler
	switch os.Args[1] {
	case "fake-issuer":
		iss, err := oidctest.New()
		if err != nil {
			log.Fatal(err)
		}
		iss.URL = "http://" + *listen
		if *issuerURL != "" {
			iss.URL = *issuerURL
		}
		handler = iss.Handler()
	case "webhook-receiver":
		secret, err := os.ReadFile(*secretFile)
		if err != nil {
			log.Fatal(err)
		}
		f, err := os.OpenFile(*out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			log.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		handler = &receiver{secret: []byte(strings.TrimSpace(string(secret))), out: f, failFirst: *failFirst}
	default:
		log.Fatalf("unknown command %q", os.Args[1])
	}
	srv := &http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

type receiver struct {
	secret    []byte
	out       io.Writer
	mu        sync.Mutex
	requests  int
	failFirst int
}

func (r *receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !notify.Verify(r.secret, body, req.Header.Get(notify.HeaderSignature)) {
		log.Printf("rejected event %s: bad signature", req.Header.Get(notify.HeaderEventID))
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests++
	if r.requests <= r.failFirst {
		log.Printf("failing request %d on purpose: %s", r.requests, body)
		http.Error(w, "try again", http.StatusServiceUnavailable)
		return
	}
	log.Printf("accepted %s", body)
	if _, err := fmt.Fprintf(r.out, "%s\n", body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
