package settings_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/solidDoWant/toolgate/api/v1alpha1"
	"github.com/solidDoWant/toolgate/internal/auth"
	"github.com/solidDoWant/toolgate/internal/settings"
	"github.com/solidDoWant/toolgate/internal/testutil"
)

func profile(namespace, name string, selector v1alpha1.ProfileSelector, fragment string) *v1alpha1.SettingsProfile {
	return &v1alpha1.SettingsProfile{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       v1alpha1.SettingsProfileSpec{Selector: selector, Settings: runtime.RawExtension{Raw: []byte(fragment)}},
	}
}

func clientProfile(namespace, name, targetClient string, selector v1alpha1.ProfileSelector, fragment string) *v1alpha1.SettingsProfile {
	obj := profile(namespace, name, selector, fragment)
	obj.Spec.Client = targetClient

	return obj
}

func TestMatches(t *testing.T) {
	alice := auth.Identity{Principal: "alice", Groups: []string{"dev", "eu"}, Attestation: auth.AttestationUser}

	tests := []struct {
		name     string
		selector v1alpha1.ProfileSelector
		want     bool
	}{
		{name: "group", selector: v1alpha1.ProfileSelector{Groups: []string{"ops", "eu"}}, want: true},
		{name: "other group", selector: v1alpha1.ProfileSelector{Groups: []string{"ops"}}},
		{name: "principal", selector: v1alpha1.ProfileSelector{Principals: []string{"alice"}}, want: true},
		{name: "other principal", selector: v1alpha1.ProfileSelector{Principals: []string{"bob"}}},
		{name: "group and attestation", selector: v1alpha1.ProfileSelector{Groups: []string{"dev"}, Attestation: auth.AttestationUser}, want: true},
		{name: "group and other attestation", selector: v1alpha1.ProfileSelector{Groups: []string{"dev"}, Attestation: auth.AttestationAttested}},
		{name: "empty selector applies to no one", selector: v1alpha1.ProfileSelector{}},
		{name: "attestation alone applies to no one", selector: v1alpha1.ProfileSelector{Attestation: auth.AttestationUser}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, settings.Matches(alice, test.selector))
		})
	}
}

func TestMergeIsPerKeyAndTheLaterProfileWins(t *testing.T) {
	merged, err := settings.Merge([]map[string]json.RawMessage{
		{"model": json.RawMessage(`"opus"`), "env": json.RawMessage(`{"FOO":"1","SHARED":"a"}`), "hooks": json.RawMessage(`{"Stop":[1]}`)},
		{"model": json.RawMessage(`"haiku"`), "env": json.RawMessage(`{"BAR":"2","SHARED":"b"}`), "hooks": json.RawMessage(`{"Start":[2]}`)},
	})
	require.NoError(t, err)

	encoded, err := json.Marshal(merged)
	require.NoError(t, err)
	assert.JSONEq(t, `{"model":"haiku","env":{"FOO":"1","BAR":"2","SHARED":"b"},"hooks":{"Start":[2]}}`, string(encoded),
		"env merges per key; other keys, like hooks, are replaced whole")
}

func TestMergeForClientAntigravityReplacesTopLevelKeysWhole(t *testing.T) {
	merged, err := settings.MergeForClient(v1alpha1.SettingsClientAntigravity, []map[string]json.RawMessage{
		{"verbosity": json.RawMessage(`"low"`), "env": json.RawMessage(`{"FOO":"1"}`), "showTips": json.RawMessage(`true`)},
		{"verbosity": json.RawMessage(`"high"`), "env": json.RawMessage(`{"BAR":"2"}`), "altScreenMode": json.RawMessage(`"auto"`)},
	})
	require.NoError(t, err)

	encoded, err := json.Marshal(merged)
	require.NoError(t, err)
	assert.JSONEq(t, `{"verbosity":"high","env":{"BAR":"2"},"showTips":true,"altScreenMode":"auto"}`, string(encoded),
		"antigravity profiles must not apply Claude Code nested key merging")
}

func TestNormalizeClient(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		want      string
		assertErr require.ErrorAssertionFunc
	}{
		{name: "empty defaults to claude-code", raw: "", want: v1alpha1.SettingsClientClaudeCode, assertErr: require.NoError},
		{name: "claude-code accepted", raw: "claude-code", want: v1alpha1.SettingsClientClaudeCode, assertErr: require.NoError},
		{name: "antigravity accepted", raw: "antigravity", want: v1alpha1.SettingsClientAntigravity, assertErr: require.NoError},
		{name: "whitespace-only rejected", raw: "   ", assertErr: require.Error},
		{name: "padded client rejected", raw: " antigravity ", assertErr: require.Error},
		{name: "unsupported rejected", raw: "unknown", assertErr: require.Error},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := settings.NormalizeClient(test.raw)
			test.assertErr(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestNestedKeysForClient(t *testing.T) {
	tests := []struct {
		name   string
		client string
		want   []string
	}{
		{name: "claude-code returns nested keys", client: v1alpha1.SettingsClientClaudeCode, want: settings.NestedKeys},
		{name: "antigravity returns nil", client: v1alpha1.SettingsClientAntigravity, want: nil},
		{name: "unknown returns nil", client: "unknown", want: nil},
		{name: "empty returns nil", client: "", want: nil},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, settings.NestedKeysForClient(test.client))
		})
	}
}

func TestHandler(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	dev := v1alpha1.ProfileSelector{Groups: []string{"dev"}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		// Listed out of name order: b-later must win over a-first.
		profile("toolgate", "b-later", dev, `{"model":"haiku","env":{"BAR":"2"}}`),
		profile("toolgate", "a-first", dev, `{"model":"opus","env":{"FOO":"1"}}`),
		clientProfile("toolgate", "b-explicit-claude", v1alpha1.SettingsClientClaudeCode, dev, `{"env":{"EXPLICIT":"3"}}`),
		clientProfile("toolgate", "a-agy", v1alpha1.SettingsClientAntigravity, dev, `{"verbosity":"low","showTips":true}`),
		clientProfile("toolgate", "b-agy", v1alpha1.SettingsClientAntigravity, dev, `{"verbosity":"high","usageIndicators":true}`),
		clientProfile("toolgate", "c-bad-client", "invalid-client", dev, `{"bad":true}`),
		profile("toolgate", "c-ops", v1alpha1.ProfileSelector{Groups: []string{"ops"}}, `{"theme":"dark"}`),
		profile("toolgate", "d-broken", dev, `{"env":"not an object"}`),
		profile("elsewhere", "e-unwatched", dev, `{"editor":"vim"}`),
	).Build()

	provider := testutil.StartOIDCProvider(t, testutil.OIDCOptions{})
	authenticator, err := auth.New(t.Context(), auth.Options{IssuerURL: provider.Issuer, Audiences: []string{provider.Audience}})
	require.NoError(t, err)

	mux := http.NewServeMux()
	handler := &settings.Handler{Reader: kube, Namespaces: []string{"toolgate"}}
	handler.Register(mux, func(next http.Handler) http.Handler { return authenticator.Middleware(next, false) })

	get := func(target, token string) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}

		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, request)

		return recorder
	}

	t.Run("unauthenticated is refused", func(t *testing.T) {
		recorder := get(settings.Path, "")
		assert.Equal(t, http.StatusUnauthorized, recorder.Code)
		assert.NotContains(t, recorder.Body.String(), "opus")
	})

	t.Run("matching profiles merged in name order excluding antigravity and invalid client", func(t *testing.T) {
		recorder := get(settings.Path, provider.MintAccessToken(t, testutil.TokenClaims{Subject: "alice", Groups: []string{"dev"}}))
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		assert.JSONEq(t, `{"model":"haiku","env":{"FOO":"1","EXPLICIT":"3","BAR":"2"}}`, recorder.Body.String())
	})

	t.Run("antigravity query returns only antigravity profiles merged in name order", func(t *testing.T) {
		recorder := get(settings.Path+"?client=antigravity", provider.MintAccessToken(t, testutil.TokenClaims{Subject: "alice", Groups: []string{"dev"}}))
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		assert.JSONEq(t, `{"verbosity":"high","showTips":true,"usageIndicators":true}`, recorder.Body.String())
	})

	t.Run("explicit claude-code query matches default behavior", func(t *testing.T) {
		recorder := get(settings.Path+"?client=claude-code", provider.MintAccessToken(t, testutil.TokenClaims{Subject: "alice", Groups: []string{"dev"}}))
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		assert.JSONEq(t, `{"model":"haiku","env":{"FOO":"1","EXPLICIT":"3","BAR":"2"}}`, recorder.Body.String())
	})

	t.Run("unsupported client query is refused", func(t *testing.T) {
		recorder := get(settings.Path+"?client=unsupported", provider.MintAccessToken(t, testutil.TokenClaims{Subject: "alice", Groups: []string{"dev"}}))
		require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
		assert.Contains(t, recorder.Body.String(), "unsupported client")
	})

	t.Run("no matching profile", func(t *testing.T) {
		recorder := get(settings.Path, provider.MintAccessToken(t, testutil.TokenClaims{Subject: "bob", Groups: []string{"qa"}}))
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		assert.JSONEq(t, `{}`, recorder.Body.String())
	})
}
