/*
Copyright 2026 The Kubernetes Authors.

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

package impersonation

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/stretchr/testify/require"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/request"
)

// clusterAuthorizer allows the given verbs per logical cluster and denies everything else.
type clusterAuthorizer map[logicalcluster.Name]map[string]bool

func (a clusterAuthorizer) Authorize(ctx context.Context, attrs authorizer.Attributes) (authorizer.Decision, string, error) {
	cluster := request.ClusterFrom(ctx)
	if cluster == nil {
		return authorizer.DecisionNoOpinion, "no cluster", nil
	}
	if a[cluster.Name][attrs.GetVerb()] {
		return authorizer.DecisionAllow, "", nil
	}
	return authorizer.DecisionNoOpinion, "", nil
}

// TestConstrainedImpersonationCacheIsClusterScoped makes sure that an impersonation
// decision cached in one logical cluster is not reused in another one.
func TestConstrainedImpersonationCacheIsClusterScoped(t *testing.T) {
	const (
		aliceWS   = logicalcluster.Name("alice-ws")
		bobWS     = logicalcluster.Name("bob-ws")
		partialWS = logicalcluster.Name("partial-ws")
	)

	authz := clusterAuthorizer{
		// alice may impersonate bob in her own workspace.
		aliceWS: {
			"impersonate-on:user-info:get": true,
			"impersonate:user-info":        true,
		},
		// alice may impersonate in general here, but not as bob. This exercises the
		// inner cache, which skips the per-user check.
		partialWS: {
			"impersonate-on:user-info:get": true,
		},
		// bobWS: alice has no impersonation rights at all.
	}

	s := runtime.NewScheme()
	metav1.AddToGroupVersion(s, metav1.SchemeGroupVersion)

	var gotUser user.Info
	h := WithConstrainedImpersonation(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotUser, _ = request.UserFrom(req.Context())
		w.WriteHeader(http.StatusOK)
	}), authz, serializer.NewCodecFactory(s))

	alice := &user.DefaultInfo{Name: "alice", Groups: []string{user.AllAuthenticated}}

	do := func(cluster logicalcluster.Name) int {
		t.Helper()
		gotUser = nil

		req := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/default/secrets/bob-db-creds", nil)
		req.Header.Set(authenticationv1.ImpersonateUserHeader, "bob")

		ctx := request.WithUser(req.Context(), alice)
		ctx = request.WithRequestInfo(ctx, &request.RequestInfo{
			IsResourceRequest: true,
			Path:              "/api/v1/namespaces/default/secrets/bob-db-creds",
			Verb:              "get",
			APIVersion:        "v1",
			Namespace:         "default",
			Resource:          "secrets",
			Name:              "bob-db-creds",
		})
		ctx = request.WithCluster(ctx, request.Cluster{Name: cluster})

		w := httptest.NewRecorder()
		h.ServeHTTP(w, req.WithContext(ctx))
		return w.Code
	}

	// Cold cache: alice cannot impersonate bob in bob's workspace.
	require.Equal(t, http.StatusForbidden, do(bobWS))

	// Prime the caches in alice's own workspace, where this is allowed.
	require.Equal(t, http.StatusOK, do(aliceWS))
	require.Equal(t, "bob", gotUser.GetName())

	// The identical request against another workspace must be authorized again
	// there, and not served from the cache.
	require.Equal(t, http.StatusForbidden, do(bobWS), "outer impersonation cache leaked across logical clusters")
	require.Nil(t, gotUser)

	// impersonate-on is allowed in partialWS, so this reaches the inner cache,
	// which must not answer the "may impersonate bob" check from alice-ws.
	require.Equal(t, http.StatusForbidden, do(partialWS), "inner impersonation cache leaked across logical clusters")
	require.Nil(t, gotUser)

	// The cached decision still works in the cluster it was made in.
	require.Equal(t, http.StatusOK, do(aliceWS))
	require.Equal(t, "bob", gotUser.GetName())
}

func TestBuildClusterKey(t *testing.T) {
	wanted := &user.DefaultInfo{Name: "bob"}
	attrs := authorizer.AttributesRecord{User: &user.DefaultInfo{Name: "alice"}, Verb: "get", Resource: "secrets"}

	key := func(c *request.Cluster) string {
		t.Helper()
		k, err := buildClusterKey(c, wanted, attrs)
		require.NoError(t, err)
		return k
	}

	upstream, err := buildKey(wanted, attrs)
	require.NoError(t, err)

	// Without a cluster the key is the upstream key.
	require.Equal(t, upstream, key(nil))

	keys := map[string]string{
		"none":     key(nil),
		"empty":    key(&request.Cluster{}),
		"a":        key(&request.Cluster{Name: "a"}),
		"b":        key(&request.Cluster{Name: "b"}),
		"wildcard": key(&request.Cluster{Wildcard: true}),
	}
	seen := map[string]string{}
	for name, k := range keys {
		if other, ok := seen[k]; ok {
			t.Fatalf("cache key for cluster %q collides with cluster %q", name, other)
		}
		seen[k] = name
	}
}
