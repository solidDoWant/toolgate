package chart

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func kindsNamed(manifests []manifest) map[string]bool {
	out := map[string]bool{}
	for _, item := range manifests {
		out[item.Kind+"/"+item.Metadata.Name] = true
	}

	return out
}

func TestModelServersAreOffByDefault(t *testing.T) {
	t.Parallel()

	names := kindsNamed(renderQuickStart(t))

	for name := range names {
		assert.NotContains(t, name, "embeddings")
	}
}

func TestModelServersRenderAndWireTheGateway(t *testing.T) {
	t.Parallel()

	manifests := renderQuickStart(t, "--set", "embeddings.server.enabled=true")
	names := kindsNamed(manifests)

	for _, name := range []string{
		"Deployment/" + releaseName + "-embeddings", "Service/" + releaseName + "-embeddings",
		"Job/" + releaseName + "-embeddings-download",
		"PersistentVolumeClaim/" + releaseName + "-models",
	} {
		assert.True(t, names[name], "renders %s", name)
	}

	var all strings.Builder

	for _, item := range manifests {
		all.Write(item.raw)

		assert.NotEqual(t, "NetworkPolicy", item.Kind)
	}

	text := all.String()
	assert.Contains(t, text, "http://"+releaseName+"-embeddings."+releaseNamespace+".svc:80")
	assert.Contains(t, text, "HF_HUB_OFFLINE")
	assert.Contains(t, text, "1536Mi")
	assert.Contains(t, text, "--tokenization-workers")
}

func TestModelServerDocumentTimeoutEnv(t *testing.T) {
	t.Parallel()

	manifests := renderQuickStart(t, "--set", "config.toolSearchEmbeddings.documentTimeout=45s")

	var all strings.Builder
	for _, item := range manifests {
		all.Write(item.raw)
	}

	text := all.String()
	assert.Contains(t, text, "TOOLGATE_TOOL_SEARCH_EMBEDDINGS_DOCUMENT_TIMEOUT")
	assert.Contains(t, text, "45s")
}

func TestModelServerURLSetByTheAdminWins(t *testing.T) {
	t.Parallel()

	manifests := renderQuickStart(t, "--set", "embeddings.server.enabled=true", "--set", "config.toolSearchEmbeddings.url=http://external:80")

	var all strings.Builder
	for _, item := range manifests {
		all.Write(item.raw)
	}

	assert.Contains(t, all.String(), "http://external:80")
	assert.NotContains(t, all.String(), "-embeddings."+releaseNamespace)
}

func TestModelServerNeedsAPinnedRevision(t *testing.T) {
	t.Parallel()

	_, err := render(t, append([]string{"embeddings.server.enabled=true", "embeddings.server.modelRevision=main"}, quickStartValues...))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "modelRevision")
}

func TestChartRendersNoNetworkPolicies(t *testing.T) {
	t.Parallel()

	configurations := map[string][]string{
		"defaults":      nil,
		"split roles":   {"--set", "config.database.migrateOnStart=false", "--set", "config.database.migrationSecret=toolgate-migrator"},
		"embeddings on": {"--set", "embeddings.server.enabled=true"},
		"scale to zero": scaleToZeroValues,
	}

	for name, args := range configurations {
		t.Run(name, func(t *testing.T) {
			for _, item := range renderQuickStart(t, args...) {
				assert.NotContains(t, []string{"NetworkPolicy", "CiliumNetworkPolicy"}, item.Kind, item.Metadata.Name)
			}
		})
	}
}
