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

package api

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/gen"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/notify"
)

// subscriberBuffer is how many events a slow SSE client may lag behind before events are dropped
// for it (best effort, spec §7).
const subscriberBuffer = 64

// Hub fans events out to the SSE streams of this API replica. It holds no events: a stream only
// sees what happens while it is connected.
type Hub struct {
	mu   sync.Mutex
	subs map[chan notify.Event]struct{}
}

// NewHub returns an empty hub.
func NewHub() *Hub { return &Hub{subs: map[chan notify.Event]struct{}{}} }

// Subscribe registers a stream. cancel unregisters it.
func (h *Hub) Subscribe() (events <-chan notify.Event, cancel func()) {
	ch := make(chan notify.Event, subscriberBuffer)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

// Publish sends ev to every stream without blocking; a stream whose buffer is full misses it.
func (h *Hub) Publish(ev notify.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

// LeaseChanged publishes the event of a lease that moved to a phase with an event.
func (h *Hub) LeaseChanged(old, cur *spawnpointv1alpha1.ServerLease) {
	if old != nil && old.Status.Phase == cur.Status.Phase {
		return
	}
	if ev, _, ok := notify.LeaseEvent(cur); ok {
		h.Publish(ev)
	}
}

// BuildChanged publishes the event of a build that moved to a phase with an event.
func (h *Hub) BuildChanged(old, cur *spawnpointv1alpha1.GameBuild) {
	if old != nil && old.Status.Phase == cur.Status.Phase {
		return
	}
	if ev, _, ok := notify.BuildEvent(cur); ok {
		h.Publish(ev)
	}
}

// Watch derives events from the phase changes of ServerLeases and GameBuilds that this replica's
// informers see (spec §7: best effort, every replica on its own). Objects listed at start and
// deletions emit nothing; only updates that change status.phase do.
func (h *Hub) Watch(ctx context.Context, c cache.Cache) error {
	leases, err := c.GetInformer(ctx, &spawnpointv1alpha1.ServerLease{})
	if err != nil {
		return err
	}
	if _, err := leases.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		UpdateFunc: func(oldObj, newObj any) {
			o, ok1 := oldObj.(*spawnpointv1alpha1.ServerLease)
			n, ok2 := newObj.(*spawnpointv1alpha1.ServerLease)
			if ok1 && ok2 {
				h.LeaseChanged(o, n)
			}
		},
	}); err != nil {
		return err
	}
	builds, err := c.GetInformer(ctx, &spawnpointv1alpha1.GameBuild{})
	if err != nil {
		return err
	}
	_, err = builds.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		UpdateFunc: func(oldObj, newObj any) {
			o, ok1 := oldObj.(*spawnpointv1alpha1.GameBuild)
			n, ok2 := newObj.(*spawnpointv1alpha1.GameBuild)
			if ok1 && ok2 {
				h.BuildChanged(o, n)
			}
		},
	})
	return err
}

// StreamEvents answers GET /v1/events with an SSE stream.
func (s *Server) StreamEvents(ctx context.Context, _ gen.StreamEventsRequestObject) (gen.StreamEventsResponseObject, error) {
	keepAlive := s.KeepAlive
	if keepAlive <= 0 {
		keepAlive = DefaultKeepAlive
	}
	return &eventStream{ctx: ctx, hub: s.Events, keepAlive: keepAlive}, nil
}

// eventStream writes the SSE stream until the client goes away or the server shuts down.
type eventStream struct {
	ctx       context.Context
	hub       *Hub
	keepAlive time.Duration
}

func (e *eventStream) VisitStreamEventsResponse(w http.ResponseWriter) error {
	events, cancel := e.hub.Subscribe()
	defer cancel()
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil {
		return err
	}
	ticker := time.NewTicker(e.keepAlive)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return nil
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return nil
			}
		case ev := <-events:
			data, err := ev.Marshal()
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", ev.ID, ev.Type, data); err != nil {
				return nil
			}
		}
		if err := rc.Flush(); err != nil {
			return nil
		}
	}
}
