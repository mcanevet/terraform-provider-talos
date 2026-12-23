// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package talos

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// typedSecretSentinels are secrets Talos redacts: they must never show up in a diff.
var typedSecretSentinels = []string{
	"SENTINEL-MACHINE-TOKEN",
	"SENTINEL-CLUSTER-SECRET",
	"SENTINEL-REG-PASS",
}

// freeFormSentinels are values Talos does not redact: they are shown, unless their path is redacted.
var freeFormSentinels = []string{
	"SENTINEL-FILE-CONTENT",
	"SENTINEL-PROXY-PASS",
	"SENTINEL-KARG",
	"SENTINEL-KUBELET-ARG",
	"SENTINEL-APISERVER-ENV",
	"SENTINEL-MANIFEST",
	"SENTINEL-HEADER",
	"SENTINEL-ETC-FILE",
	"SENTINEL-EXT-ENV",
	"SENTINEL-ENV-VAR",
	"SENTINEL-STATIC-POD",
	"SENTINEL-URL-PASS",
}

// allRedactPaths redact every free-form value of testMachineConfig.
var allRedactPaths = []string{
	"machine.files.*.content",
	"machine.env",
	"machine.install.extraKernelArgs",
	"machine.nodeLabels",
	"machine.kubelet.extraArgs",
	"cluster.apiServer.env",
	"cluster.inlineManifests.*.contents",
	"KubeExternalManifestConfig.headers",
	"EnvironmentConfig.variables",
	"EtcFileConfig.contents",
	"KubeInlineManifestConfig.manifest",
	"ExtensionServiceConfig.environment",
}

// testMachineConfig renders a config holding every kind of secret: typed ones (redacted by
// Talos), free-form ones (masked by the provider) and multi-document ones. suffix makes the
// secret values differ between two renderings, wipe is a non-secret value.
func testMachineConfig(suffix string, wipe bool) string {
	cfg := `version: v1alpha1
machine:
  type: controlplane
  token: SENTINEL-MACHINE-TOKEN` + suffix + `
  files:
    - content: SENTINEL-FILE-CONTENT` + suffix + `
      path: /var/etc/example
      permissions: 0o644
      op: create
  env:
    HTTPS_PROXY: http://user:SENTINEL-PROXY-PASS` + suffix + `@proxy:3128
  nodeLabels:
    example: https://user:SENTINEL-URL-PASS` + suffix + `@example.com/path
  kubelet:
    extraArgs:
      example: SENTINEL-KUBELET-ARG` + suffix + `
  install:
    image: ghcr.io/siderolabs/installer:v1.15.0
    wipe: ` + boolString(wipe) + `
    extraKernelArgs:
      - example=SENTINEL-KARG` + suffix + `
  registries:
    config:
      registry.example.com:
        auth:
          username: user
          password: SENTINEL-REG-PASS` + suffix + `
cluster:
  secret: SENTINEL-CLUSTER-SECRET` + suffix + `
  apiServer:
    env:
      EXAMPLE: SENTINEL-APISERVER-ENV` + suffix + `
  inlineManifests:
    - name: example
      contents: SENTINEL-MANIFEST` + suffix + `
---
apiVersion: v1alpha1
kind: KubeExternalManifestConfig
name: example
url: https://example.com/manifest.yaml
headers:
  Authorization: Bearer SENTINEL-HEADER` + suffix + `
---
apiVersion: v1alpha1
kind: EnvironmentConfig
variables:
  EXAMPLE: SENTINEL-ENV-VAR` + suffix + `
---
apiVersion: v1alpha1
kind: EtcFileConfig
name: example
mode: 0o644
contents: SENTINEL-ETC-FILE` + suffix + `
---
apiVersion: v1alpha1
kind: KubeInlineManifestConfig
name: example
manifest: SENTINEL-STATIC-POD` + suffix + `
---
apiVersion: v1alpha1
kind: ExtensionServiceConfig
name: example
environment:
  - EXAMPLE=SENTINEL-EXT-ENV` + suffix + `
`

	return cfg
}

func boolString(b bool) string {
	if b {
		return "true"
	}

	return "false"
}

func assertNoSentinel(t *testing.T, s string, sentinels ...[]string) {
	t.Helper()

	for _, list := range sentinels {
		for _, sentinel := range list {
			assert.NotContains(t, s, sentinel, "secret leaked")
		}
	}
}

func TestRedactedConfigDiffShowsNonSecretChanges(t *testing.T) {
	t.Parallel()

	diff, unmatched, err := redactedConfigDiff([]byte(testMachineConfig("", false)), []byte(testMachineConfig("", true)), nil)
	require.NoError(t, err)
	assert.Empty(t, unmatched)

	assert.Contains(t, diff, "-    wipe: false")
	assert.Contains(t, diff, "+    wipe: true")
}

func TestRedactedConfigDiffRedactsTheSecretsOfTalos(t *testing.T) {
	t.Parallel()

	// every secret differs between the two sides, and so does a non-secret value
	diff, _, err := redactedConfigDiff([]byte(testMachineConfig("-OLD", false)), []byte(testMachineConfig("-NEW", true)), nil)
	require.NoError(t, err)

	assert.Contains(t, diff, "+    wipe: true")
	assertNoSentinel(t, diff, typedSecretSentinels)
}

func TestRedactedConfigDiffShowsOtherFieldsByDefault(t *testing.T) {
	t.Parallel()

	diff, _, err := redactedConfigDiff([]byte(testMachineConfig("-OLD", false)), []byte(testMachineConfig("-NEW", false)), nil)
	require.NoError(t, err)

	// nothing but the secrets of Talos is redacted: the changes of env, files, ... are visible
	assert.Contains(t, diff, "-    HTTPS_PROXY: http://user:SENTINEL-PROXY-PASS-OLD@proxy:3128")
	assert.Contains(t, diff, "+    HTTPS_PROXY: http://user:SENTINEL-PROXY-PASS-NEW@proxy:3128")
	assert.Contains(t, diff, "SENTINEL-HEADER-NEW")
	assertNoSentinel(t, diff, typedSecretSentinels)
}

func TestRedactedConfigDiffRedactsExtraPaths(t *testing.T) {
	t.Parallel()

	diff, unmatched, err := redactedConfigDiff(
		[]byte(testMachineConfig("-OLD", false)), []byte(testMachineConfig("-NEW", true)), allRedactPaths,
	)
	require.NoError(t, err)
	assert.Empty(t, unmatched)

	assert.Contains(t, diff, "+    wipe: true")
	assertNoSentinel(t, diff, typedSecretSentinels, freeFormSentinels)
	assert.NotContains(t, diff, "-OLD")
	assert.NotContains(t, diff, "-NEW")
}

func TestRedactedConfigDiffSecretOnlyChangeIsEmpty(t *testing.T) {
	t.Parallel()

	diff, _, err := redactedConfigDiff(
		[]byte(testMachineConfig("-OLD", false)), []byte(testMachineConfig("-NEW", false)), allRedactPaths,
	)
	require.NoError(t, err)

	// the redacted texts are identical: the caller reports that redacted values changed
	assert.Empty(t, diff)
}

func TestRedactedConfigDiffIdentical(t *testing.T) {
	t.Parallel()

	diff, _, err := redactedConfigDiff([]byte(testMachineConfig("", false)), []byte(testMachineConfig("", false)), nil)
	require.NoError(t, err)
	assert.Empty(t, diff)
}

func TestRedactedConfigDiffUnmatchedPaths(t *testing.T) {
	t.Parallel()

	_, unmatched, err := redactedConfigDiff(
		[]byte(testMachineConfig("", false)), []byte(testMachineConfig("", false)),
		[]string{"machine.env", "machine.nope", "cluster.inlineManifests.*.nope", "NoSuchKind.field", "EnvironmentConfig.variables"},
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"machine.nope", "cluster.inlineManifests.*.nope", "NoSuchKind.field"}, unmatched)
}

func TestRedactedConfigDiffListIndexPath(t *testing.T) {
	t.Parallel()

	redacted, err := redactConfig([]byte(testMachineConfig("", false)), []string{"machine.files.0.content", "machine.files.1.content"},
		map[string]bool{})
	require.NoError(t, err)

	assert.NotContains(t, redacted, "SENTINEL-FILE-CONTENT")

	matched := map[string]bool{}
	_, err = redactConfig([]byte(testMachineConfig("", false)), []string{"machine.files.0.content", "machine.files.1.content"}, matched)
	require.NoError(t, err)
	assert.True(t, matched["machine.files.0.content"])
	assert.False(t, matched["machine.files.1.content"], "there is a single file")
}

func TestRedactConfigLeadingEmptyDocument(t *testing.T) {
	t.Parallel()

	redacted, err := redactConfig([]byte("---\n"+testMachineConfig("", false)), nil, map[string]bool{})
	require.NoError(t, err)
	assert.False(t, strings.HasPrefix(redacted, "---"), "stray document separator")
}

func TestRedactedConfigDiffInvalidInputDoesNotLeak(t *testing.T) {
	t.Parallel()

	invalid := "machine:\n  token: SENTINEL-MACHINE-TOKEN\n  unknownField: SENTINEL-CLUSTER-SECRET\n  : [\n"

	_, _, err := redactedConfigDiff([]byte(invalid), []byte(testMachineConfig("", false)), nil)
	require.Error(t, err)
	assertNoSentinel(t, err.Error(), typedSecretSentinels, freeFormSentinels)

	_, _, err = redactedConfigDiff([]byte(testMachineConfig("", false)), []byte(invalid), nil)
	require.Error(t, err)
	assertNoSentinel(t, err.Error(), typedSecretSentinels, freeFormSentinels)
}

func TestRedactedConfigDiffNilLiveConfig(t *testing.T) {
	t.Parallel()

	diff, _, err := redactedConfigDiff(nil, []byte(testMachineConfig("", false)), allRedactPaths)
	require.NoError(t, err)

	assert.Contains(t, diff, "+    wipe: false")
	assertNoSentinel(t, diff, typedSecretSentinels, freeFormSentinels)
}

func TestTruncateConfigDiff(t *testing.T) {
	t.Parallel()

	lines := make([]string, 0, 500)
	for i := range 500 {
		lines = append(lines, "+line "+strings.Repeat("x", i%7))
	}

	out := truncateConfigDiff(strings.Join(lines, "\n"), 100)

	assert.Contains(t, out, "truncated")
	assert.LessOrEqual(t, strings.Count(out, "\n"), 102)

	short := "+a\n-b\n"
	assert.Equal(t, short, truncateConfigDiff(short, 100))
}

func TestRedactedConfigDiffKeepsKeysOfMaskedMaps(t *testing.T) {
	t.Parallel()

	redacted, err := redactConfig([]byte(testMachineConfig("", false)), allRedactPaths, map[string]bool{})
	require.NoError(t, err)

	assert.Contains(t, redacted, "HTTPS_PROXY: REDACTED")
	assert.Contains(t, redacted, "Authorization: REDACTED")
	assertNoSentinel(t, redacted, typedSecretSentinels, freeFormSentinels)
}

func TestConfigDiffWarning(t *testing.T) {
	t.Parallel()

	detail := configDiffWarningDetail("10.0.0.1",
		[]byte(testMachineConfig("-OLD", false)), []byte(testMachineConfig("-NEW", true)), allRedactPaths)
	assert.Contains(t, detail, "10.0.0.1")
	assert.Contains(t, detail, "+    wipe: true")
	assertNoSentinel(t, detail, typedSecretSentinels, freeFormSentinels)

	detail = configDiffWarningDetail("10.0.0.1",
		[]byte(testMachineConfig("-OLD", false)), []byte(testMachineConfig("-NEW", false)), allRedactPaths)
	assert.Contains(t, detail, "only values which are redacted changed")
	assertNoSentinel(t, detail, typedSecretSentinels, freeFormSentinels)

	detail = configDiffWarningDetail("10.0.0.1",
		[]byte(testMachineConfig("", false)), []byte(testMachineConfig("", true)), []string{"machine.typo"})
	assert.Contains(t, detail, "matched nothing")
	assert.Contains(t, detail, "machine.typo")

	detail = configDiffWarningDetail("10.0.0.1", []byte("machine: [SENTINEL-MACHINE-TOKEN"), []byte(testMachineConfig("", false)), nil)
	assert.Contains(t, detail, "can't be shown")
	assertNoSentinel(t, detail, typedSecretSentinels, freeFormSentinels)
}

func testMachinePlan(t *testing.T) *talosMachineResourceModel {
	t.Helper()

	bundle, err := secrets.NewBundle(secrets.NewFixedClock(time.Now()), config.TalosVersionCurrent)
	require.NoError(t, err)

	cc, err := generateClientConfigurationWithTTL(bundle, time.Hour)
	require.NoError(t, err)

	obj, diags := types.ObjectValueFrom(t.Context(), map[string]attr.Type{
		"ca_certificate":     types.StringType,
		"client_certificate": types.StringType,
		"client_key":         types.StringType,
	}, cc)
	require.False(t, diags.HasError())

	return &talosMachineResourceModel{
		Node:                types.StringValue("10.0.0.1"),
		Endpoint:            types.StringValue("10.0.0.1"),
		ClientConfiguration: obj,
		ShowConfigDiff:      types.BoolValue(true),
	}
}

func TestAddConfigDiffWarning(t *testing.T) {
	t.Parallel()

	plan := testMachinePlan(t)

	t.Run("shows the redacted diff of the live config", func(t *testing.T) {
		t.Parallel()

		var (
			diags    diag.Diagnostics
			gotNode  string
			fetchEnd string
		)

		fetch := func(_ context.Context, endpoint, node string, talosConfig *clientconfig.Config) ([]byte, error) {
			require.NotNil(t, talosConfig)

			fetchEnd, gotNode = endpoint, node

			return []byte(testMachineConfig("-LIVE", false)), nil
		}

		withPaths := *plan
		withPaths.ConfigDiffRedactPaths = types.ListValueMust(types.StringType, []attr.Value{
			types.StringValue("machine.env"), types.StringValue("machine.files.*.content"),
		})

		addConfigDiffWarning(t.Context(), &diags, &withPaths, []byte(testMachineConfig("-PLANNED", true)), fetch)

		assert.Equal(t, "10.0.0.1", gotNode)
		assert.Equal(t, "10.0.0.1", fetchEnd)
		require.Len(t, diags, 1)
		assert.Equal(t, diag.SeverityWarning, diags[0].Severity())
		assert.Equal(t, configDiffWarningSummary, diags[0].Summary())
		assert.Contains(t, diags[0].Detail(), "+    wipe: true")
		assertNoSentinel(t, diags[0].Summary()+diags[0].Detail(), typedSecretSentinels)
		// the configured paths are redacted, the other values are shown
		assert.NotContains(t, diags[0].Detail(), "SENTINEL-PROXY-PASS")
		assert.NotContains(t, diags[0].Detail(), "SENTINEL-FILE-CONTENT")
		assert.Contains(t, diags[0].Detail(), "SENTINEL-HEADER-PLANNED")
	})

	t.Run("an unreachable node only warns, without any content", func(t *testing.T) {
		t.Parallel()

		var diags diag.Diagnostics

		fetch := func(context.Context, string, string, *clientconfig.Config) ([]byte, error) {
			return nil, errors.New("connection refused")
		}

		addConfigDiffWarning(t.Context(), &diags, plan, []byte(testMachineConfig("", true)), fetch)

		require.Len(t, diags, 1)
		assert.Equal(t, diag.SeverityWarning, diags[0].Severity())
		assert.Contains(t, diags[0].Detail(), "connection refused")
		assertNoSentinel(t, diags[0].Detail(), typedSecretSentinels, freeFormSentinels)
	})

	t.Run("nothing is fetched when the node, the client configuration or the paths to redact are not known", func(t *testing.T) {
		t.Parallel()

		fetch := func(context.Context, string, string, *clientconfig.Config) ([]byte, error) {
			t.Error("fetched the live config")

			return nil, nil
		}

		unknownNode := *plan
		unknownNode.Node = types.StringUnknown()

		noClient := *plan
		noClient.ClientConfiguration = basetypes.NewObjectNull(plan.ClientConfiguration.AttributeTypes(t.Context()))

		unknownPaths := *plan
		unknownPaths.ConfigDiffRedactPaths = types.ListUnknown(types.StringType)

		for _, p := range []*talosMachineResourceModel{&unknownNode, &noClient, &unknownPaths} {
			var diags diag.Diagnostics

			addConfigDiffWarning(t.Context(), &diags, p, []byte(testMachineConfig("", true)), fetch)
			assert.Empty(t, diags)
		}
	})
}
