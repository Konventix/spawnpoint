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
	"crypto/subtle"
	"net/http"
	"strconv"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/internalgen"
)

// rconStaleRetryAfter is the Retry-After while the RCON Secret of an earlier GameServer of the same
// name waits for the garbage collector.
const rconStaleRetryAfter = 5

// kindGameServer is the Kind of Agones GameServers in owner references.
const kindGameServer = "GameServer"

var ptRCONPasswordConflict = problemType{"rcon-password-conflict", http.StatusConflict, "Another RCON password is stored"}

// StoreRconPassword stores the calling GameServer's RCON password in its Secret "<gameserver>-rcon"
// (spec §7, §9): immutable, owned by the GameServer, idempotent for the same password, 409 for
// another one. The password is never logged; the audit line names GameServer, pod and result.
func (s *InternalServer) StoreRconPassword(ctx context.Context, req internalgen.StoreRconPasswordRequestObject) (internalgen.StoreRconPasswordResponseObject, error) {
	id := identityFrom(ctx)
	if id == nil || req.Body == nil {
		return blankProblem(ctx, http.StatusBadRequest, "gameServer and password are required"), nil
	}
	gsName, password := req.Body.GameServer, req.Body.Password
	audit := s.Audit.WithValues("gameServer", gsName, "pod", id.podName)
	if gsName != id.podName {
		audit.Info("RCON password rejected", "result", "game server mismatch")
		return problem(ctx, ptGameServerMismatch, "token is bound to pod "+id.podName), nil
	}
	name := spawnpointv1alpha1.RCONSecretName(gsName)
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return blankProblem(ctx, http.StatusBadRequest, "gameServer is too long for the name of its RCON Secret"), nil
	}
	if prob := s.checkPod(ctx, id, gsName); prob != nil {
		audit.Info("RCON password rejected", "result", prob.Title)
		return prob, nil
	}
	gs := &agonesv1.GameServer{}
	err := s.APIReader.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: gsName}, gs)
	switch {
	case apierrors.IsNotFound(err) || (err == nil && !gs.DeletionTimestamp.IsZero()):
		audit.Info("RCON password rejected", "result", "game server not found")
		return blankProblem(ctx, http.StatusNotFound, "no GameServer "+gsName), nil
	case err != nil:
		s.Log.Error(err, "Reading the GameServer failed", "gameServer", gsName)
		return unavailable(ctx, "the Kubernetes API is not available"), nil
	}

	result, prob := s.storeRCONSecret(ctx, gs, name, password)
	if prob != nil {
		audit.Info("RCON password rejected", "secret", name, "result", prob.Title)
		return prob, nil
	}
	audit.Info("RCON password stored", "secret", name, "result", result)
	return internalgen.StoreRconPassword200JSONResponse{
		Body:    internalgen.RconPasswordResponse{GameServer: gsName, Secret: name},
		Headers: internalgen.StoreRconPassword200ResponseHeaders{CacheControl: new("no-store")},
	}, nil
}

// storeRCONSecret creates the Secret, or accepts an existing one of this GameServer with the same
// password. It reports "created" or "unchanged".
func (s *InternalServer) storeRCONSecret(ctx context.Context, gs *agonesv1.GameServer, name, password string) (string, *Problem) {
	want := newRCONSecret(gs, name, password)
	err := s.Client.Create(ctx, want)
	switch {
	case err == nil:
		return "created", nil
	case !apierrors.IsAlreadyExists(err):
		s.Log.Error(err, "Creating the RCON Secret failed", "secret", name)
		return "", unavailable(ctx, "the Kubernetes API is not available")
	}
	// It exists: a retry of this sidecar, a concurrent call, or someone else's Secret.
	existing := &corev1.Secret{}
	if err := s.APIReader.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: name}, existing); err != nil {
		if apierrors.IsNotFound(err) {
			// Deleted in between (garbage collection of an earlier GameServer's Secret).
			return "", unavailable(ctx, "the RCON Secret is being replaced, retry")
		}
		s.Log.Error(err, "Reading the RCON Secret failed", "secret", name)
		return "", unavailable(ctx, "the Kubernetes API is not available")
	}
	owner := metav1.GetControllerOf(existing)
	switch {
	case owner != nil && owner.UID == gs.UID:
	case owner != nil && owner.Kind == kindGameServer && owner.Name == gs.Name:
		// An earlier GameServer of the same name; the garbage collector removes its Secret.
		return "", unavailable(ctx, "the RCON Secret of an earlier GameServer "+gs.Name+" is not garbage-collected yet").
			withHeader("Retry-After", strconv.Itoa(rconStaleRetryAfter))
	default:
		s.Log.Info("RCON Secret exists but does not belong to the GameServer", "secret", name, "gameServer", gs.Name)
		return "", problem(ctx, ptRCONPasswordConflict, "Secret "+name+" does not belong to GameServer "+gs.Name)
	}
	if subtle.ConstantTimeCompare(existing.Data[spawnpointv1alpha1.RCONSecretKey], []byte(password)) != 1 {
		return "", problem(ctx, ptRCONPasswordConflict, "Secret "+name+" holds another password")
	}
	return "unchanged", nil
}

func newRCONSecret(gs *agonesv1.GameServer, name, password string) *corev1.Secret {
	labels := map[string]string{
		"app.kubernetes.io/name":       "spawnpoint",
		"app.kubernetes.io/managed-by": "spawnpoint",
	}
	if len(validation.IsValidLabelValue(gs.Name)) == 0 {
		labels[spawnpointv1alpha1.LabelGameServer] = gs.Name
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: gs.Namespace,
			Labels:    labels,
			// No blockOwnerDeletion: setting it would need update on gameservers/finalizers.
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: agonesv1.SchemeGroupVersion.String(),
				Kind:       kindGameServer,
				Name:       gs.Name,
				UID:        gs.UID,
				Controller: new(true),
			}},
		},
		Immutable: new(true),
		Type:      corev1.SecretTypeOpaque,
		Data:      map[string][]byte{spawnpointv1alpha1.RCONSecretKey: []byte(password)},
	}
}

// VisitStoreRconPasswordResponse lets a Problem answer the RCON password operation.
func (p *Problem) VisitStoreRconPasswordResponse(w http.ResponseWriter) error { return p.write(w) }
