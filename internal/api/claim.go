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
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
	"net/http"
	"slices"
	"strconv"
	"strings"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/internalgen"
)

// ClaimToken assigns a free SteamServerAccount to the calling pod's GameServer and returns its
// token (spec §7). Idempotent per GameServer. The token is never logged.
func (s *InternalServer) ClaimToken(ctx context.Context, req internalgen.ClaimTokenRequestObject) (internalgen.ClaimTokenResponseObject, error) {
	id := identityFrom(ctx)
	if id == nil || req.Body == nil {
		return blankProblem(ctx, http.StatusBadRequest, "gameServer is required"), nil
	}
	gsName := req.Body.GameServer
	audit := s.Audit.WithValues("gameServer", gsName, "pod", id.podName)
	if gsName != id.podName {
		audit.Info("Token claim rejected", "result", "game server mismatch")
		return problem(ctx, ptGameServerMismatch, "token is bound to pod "+id.podName), nil
	}
	if _, prob := s.podGameServer(ctx, id, gsName); prob != nil {
		audit.Info("Token claim rejected", "result", prob.Title)
		return prob, nil
	}

	account, token, prob := s.claim(ctx, gsName)
	if prob != nil {
		audit.Info("Token claim failed", "result", prob.Title)
		return prob, nil
	}
	audit.Info("Token claimed", "account", account.Name, "result", "granted")
	return internalgen.ClaimToken200JSONResponse{
		Body: internalgen.ClaimResponse{
			GameServer: gsName,
			Account:    account.Name,
			AppId:      account.Spec.AppID,
			Token:      token,
		},
		Headers: internalgen.ClaimToken200ResponseHeaders{CacheControl: new("no-store")},
	}, nil
}

// podGameServer returns the GameServer gsName after checking that the token's pod still exists with
// that UID and is controlled by exactly this GameServer: the pod's controller reference must carry
// the GameServer's UID, not only its name, so a pod of an earlier GameServer of the same name cannot
// act for the new one (403). A missing or deleting GameServer is 404.
func (s *InternalServer) podGameServer(ctx context.Context, id *podIdentity, gsName string) (*agonesv1.GameServer, *Problem) {
	pod := &corev1.Pod{}
	err := s.APIReader.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: id.podName}, pod)
	switch {
	case apierrors.IsNotFound(err):
		return nil, blankProblem(ctx, http.StatusForbidden, "the pod of the token no longer exists")
	case err != nil:
		s.Log.Error(err, "Reading the pod failed", "pod", id.podName)
		return nil, unavailable(ctx, "the Kubernetes API is not available")
	case string(pod.UID) != id.podUID:
		return nil, blankProblem(ctx, http.StatusForbidden, "the pod of the token no longer exists")
	}
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != kindGameServer || !strings.HasPrefix(owner.APIVersion, agonesv1.SchemeGroupVersion.Group+"/") ||
		owner.Name != gsName {
		return nil, blankProblem(ctx, http.StatusForbidden, "the pod of the token does not belong to GameServer "+gsName)
	}
	gs := &agonesv1.GameServer{}
	err = s.APIReader.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: gsName}, gs)
	switch {
	case apierrors.IsNotFound(err) || (err == nil && !gs.DeletionTimestamp.IsZero()):
		return nil, blankProblem(ctx, http.StatusNotFound, "no GameServer "+gsName)
	case err != nil:
		s.Log.Error(err, "Reading the GameServer failed", "gameServer", gsName)
		return nil, unavailable(ctx, "the Kubernetes API is not available")
	case owner.UID != gs.UID:
		return nil, blankProblem(ctx, http.StatusForbidden, "the pod of the token belongs to an earlier GameServer "+gsName)
	}
	return gs, nil
}

// claim returns the account assigned to the GameServer, assigning a free one if there is none
// (spec §7): optimistic concurrency on the account's status and a fresh list after every conflict
// (the competitor may have been the same GameServer). The free accounts are tried in an order
// fixed per GameServer (claimOrder): concurrent claims of different GameServers mostly try
// different accounts, two claims of the same GameServer try the same ones and meet.
func (s *InternalServer) claim(ctx context.Context, gsName string) (*spawnpointv1alpha1.SteamServerAccount, string, *Problem) {
	for range defaultClaimRounds {
		list := &spawnpointv1alpha1.SteamServerAccountList{}
		if err := s.APIReader.List(ctx, list, client.InNamespace(s.Namespace)); err != nil {
			s.Log.Error(err, "Listing SteamServerAccounts failed")
			return nil, "", unavailable(ctx, "the Kubernetes API is not available")
		}
		slices.SortFunc(list.Items, func(a, b spawnpointv1alpha1.SteamServerAccount) int { return strings.Compare(a.Name, b.Name) })
		for i := range list.Items {
			if a := &list.Items[i]; a.Status.AssignedTo == gsName {
				token, prob := s.readToken(ctx, a)
				return a, token, prob
			}
		}
		var conflict bool
		var free []*spawnpointv1alpha1.SteamServerAccount
		for i := range list.Items {
			if claimable(&list.Items[i]) {
				free = append(free, &list.Items[i])
			}
		}
		slices.SortFunc(free, func(a, b *spawnpointv1alpha1.SteamServerAccount) int {
			return cmp.Or(cmp.Compare(claimOrder(gsName, a.Name), claimOrder(gsName, b.Name)), strings.Compare(a.Name, b.Name))
		})
		for _, a := range free {
			before := a.DeepCopy()
			now := metav1.NewTime(s.now())
			a.Status.Phase = spawnpointv1alpha1.SteamAccountPhaseAssigned
			a.Status.AssignedTo = gsName
			a.Status.AssignedAt = &now
			err := s.Client.Status().Patch(ctx, a, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				conflict = true
				break
			}
			if err != nil {
				s.Log.Error(err, "Assigning a SteamServerAccount failed", "account", a.Name)
				return nil, "", unavailable(ctx, "the Kubernetes API is not available")
			}
			token, prob := s.readToken(ctx, a)
			return a, token, prob
		}
		if !conflict {
			return nil, "", problem(ctx, ptTokenPoolExhausted, "no free Steam server account, retry later").
				withHeader("Retry-After", strconv.Itoa(poolExhaustedRetryAfter))
		}
	}
	return nil, "", unavailable(ctx, "too many concurrent claims, retry later")
}

// claimOrder is the rank of an account in the claim order of a GameServer.
func claimOrder(gsName, account string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(gsName + "/" + account))
	return h.Sum64()
}

// claimable reports whether a claim may take the account: Free with a ready token, not deleted.
func claimable(a *spawnpointv1alpha1.SteamServerAccount) bool {
	return a.Status.Phase == spawnpointv1alpha1.SteamAccountPhaseFree && a.Status.AssignedTo == "" &&
		a.DeletionTimestamp.IsZero() && a.Status.TokenSecretRef != "" &&
		meta.IsStatusConditionTrue(a.Status.Conditions, spawnpointv1alpha1.SteamAccountConditionTokenReady)
}

// readToken reads the token of an account from its Secret, which must belong to the account.
func (s *InternalServer) readToken(ctx context.Context, a *spawnpointv1alpha1.SteamServerAccount) (string, *Problem) {
	name := a.Status.TokenSecretRef
	if name == "" {
		name = spawnpointv1alpha1.SteamTokenSecretName(a.Name)
	}
	secret := &corev1.Secret{}
	err := s.APIReader.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: name}, secret)
	switch {
	case apierrors.IsNotFound(err):
		return "", unavailable(ctx, fmt.Sprintf("the token of account %s is not available yet", a.Name))
	case err != nil:
		s.Log.Error(err, "Reading the token Secret failed", "account", a.Name)
		return "", unavailable(ctx, "the Kubernetes API is not available")
	case !metav1.IsControlledBy(secret, a):
		s.Log.Info("Token Secret does not belong to the account", "account", a.Name, "secret", name)
		return "", unavailable(ctx, fmt.Sprintf("the token of account %s is not available", a.Name))
	}
	token := strings.TrimSpace(string(secret.Data[spawnpointv1alpha1.SteamTokenSecretKey]))
	if token == "" {
		return "", unavailable(ctx, fmt.Sprintf("the token of account %s is not available yet", a.Name))
	}
	return token, nil
}
