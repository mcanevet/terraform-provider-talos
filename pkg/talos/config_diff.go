// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package talos

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/textdiff"
	"go.yaml.in/yaml/v4"
)

const (
	// maxConfigDiffLines bounds the redacted config diff shown at plan time.
	maxConfigDiffLines = 200

	// configDiffFetchTimeout bounds reading the active machine configuration of the node at plan time.
	configDiffFetchTimeout = 15 * time.Second
)

// errConfigDiff is returned for every failure of the redacted diff. It never wraps the
// underlying error, as parser errors can quote the (secret) content being parsed.
var errConfigDiff = errors.New("failed to render the redacted machine configuration")

// redactedConfigDiff returns the unified diff between two machine configurations (the live one can be empty),
// after the secrets of both were redacted. It is empty when the redacted configurations are the same.
//
// The secrets Talos knows of are redacted (RedactSecrets), and so are the values at extraPaths (see maskPath).
// Anything else is shown as is. It also returns the extraPaths which matched nothing in either configuration.
// Neither the returned diff nor the error ever contains a value of the configurations: parsing errors are not
// propagated, as they can quote the content.
func redactedConfigDiff(live, desired []byte, extraPaths []string) (diff string, unmatched []string, err error) {
	defer func() {
		if recover() != nil { // never print the recovered value, it could hold content
			diff, unmatched, err = "", nil, errConfigDiff
		}
	}()

	matched := make(map[string]bool, len(extraPaths))

	liveRedacted, err := redactConfig(live, extraPaths, matched)
	if err != nil {
		return "", nil, err
	}

	desiredRedacted, err := redactConfig(desired, extraPaths, matched)
	if err != nil {
		return "", nil, err
	}

	diff, err = textdiff.Diff(liveRedacted, desiredRedacted)
	if err != nil {
		return "", nil, errConfigDiff
	}

	for _, path := range extraPaths {
		if !matched[path] {
			unmatched = append(unmatched, path)
		}
	}

	return diff, unmatched, nil
}

// redactConfig returns the YAML of the machine configuration with all secrets redacted.
func redactConfig(raw []byte, extraPaths []string, matched map[string]bool) (string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", nil
	}

	provider, err := configloader.NewFromBytes(raw)
	if err != nil {
		return "", errConfigDiff
	}

	encoded, err := provider.RedactSecrets(constants.Redacted).EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
	if err != nil {
		return "", errConfigDiff
	}

	return maskPaths(encoded, extraPaths, matched)
}

// maskPaths masks the values at the paths in every document of the (multi-document) YAML, and records
// the paths which matched something.
func maskPaths(encoded []byte, paths []string, matched map[string]bool) (string, error) {
	var out bytes.Buffer

	decoder := yaml.NewDecoder(bytes.NewReader(encoded))

	for {
		var doc yaml.Node

		if err := decoder.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}

			return "", errConfigDiff
		}

		if len(doc.Content) == 0 {
			continue
		}

		root := doc.Content[0]

		maskDocument(root, paths, matched)

		if out.Len() > 0 {
			out.WriteString("---\n")
		}

		enc := yaml.NewEncoder(&out)
		enc.SetIndent(2)

		if err := enc.Encode(&doc); err != nil {
			return "", errConfigDiff
		}

		if err := enc.Close(); err != nil {
			return "", errConfigDiff
		}
	}

	return out.String(), nil
}

// maskDocument masks the paths in a document. A path of a multi-document config starts with its kind
// (e.g. EnvironmentConfig.variables), the others are paths of the v1alpha1 config (e.g. machine.env).
func maskDocument(root *yaml.Node, paths []string, matched map[string]bool) {
	if root.Kind != yaml.MappingNode {
		return
	}

	kind := ""
	if node := mappingValue(root, "kind"); node != nil {
		kind = node.Value
	}

	for _, path := range paths {
		segments := strings.Split(path, ".")

		if kind != "" {
			if segments[0] != kind {
				continue
			}

			segments = segments[1:]
		}

		if len(segments) > 0 && maskPath(root, segments) {
			matched[path] = true
		}
	}
}

// maskPath masks the values of the node at the path below node, and tells whether the path matched.
// A "*" matches every item of a list, and every value of a map. A number matches the item of a list at this index.
func maskPath(node *yaml.Node, path []string) bool {
	if node == nil {
		return false
	}

	if len(path) == 0 {
		maskNode(node)

		return true
	}

	matched := false

	switch {
	case node.Kind == yaml.SequenceNode && path[0] == "*":
		for _, item := range node.Content {
			matched = maskPath(item, path[1:]) || matched
		}
	case node.Kind == yaml.SequenceNode:
		if index, err := strconv.Atoi(path[0]); err == nil && index >= 0 && index < len(node.Content) {
			matched = maskPath(node.Content[index], path[1:])
		}
	case node.Kind == yaml.MappingNode && path[0] == "*":
		for i := 1; i < len(node.Content); i += 2 {
			matched = maskPath(node.Content[i], path[1:]) || matched
		}
	case node.Kind == yaml.MappingNode:
		matched = maskPath(mappingValue(node, path[0]), path[1:])
	}

	return matched
}

// maskNode replaces every scalar below node with the redaction placeholder.
func maskNode(node *yaml.Node) {
	if node.Kind == yaml.ScalarNode {
		node.Value = constants.Redacted
		node.Tag = "!!str"
		node.Style = 0

		return
	}

	if node.Kind == yaml.MappingNode {
		// keep the keys (e.g. the names of the environment variables), mask the values
		for i := 1; i < len(node.Content); i += 2 {
			maskNode(node.Content[i])
		}

		return
	}

	for _, child := range node.Content {
		maskNode(child)
	}
}

// mappingValue returns the value of the key of a mapping node.
func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node.Kind != yaml.MappingNode {
		return nil
	}

	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}

	return nil
}

// truncateConfigDiff keeps the first maxLines lines of the diff.
func truncateConfigDiff(diff string, maxLines int) string {
	lines := strings.SplitAfter(diff, "\n")
	if len(lines) <= maxLines {
		return diff
	}

	return strings.Join(lines[:maxLines], "") + fmt.Sprintf("\n... (diff truncated, %d more lines)\n", len(lines)-maxLines)
}

// configDiffWarningSummary is the summary of the plan warning showing the redacted config diff.
const configDiffWarningSummary = "Machine configuration changes (secrets redacted)"

// configDiffWarningDetail returns the detail of the plan warning showing the redacted diff between the
// active machine configuration of the node and the planned one. It only holds redacted content.
func configDiffWarningDetail(node string, live, desired []byte, extraPaths []string) string {
	diff, unmatched, err := redactedConfigDiff(live, desired, extraPaths)
	if err != nil {
		return fmt.Sprintf("Node %s: the diff of the machine configuration can't be shown: %v.", node, err)
	}

	var detail strings.Builder

	if len(unmatched) > 0 {
		fmt.Fprintf(&detail, "Node %s: these config_diff_redact_paths matched nothing, check them: %s. "+
			"A secret in such a path is NOT redacted.\n\n", node, strings.Join(unmatched, ", "))
	}

	if diff == "" {
		fmt.Fprintf(&detail, "Node %s: the redacted active and planned machine configurations are the same, "+
			"only values which are redacted changed.", node)

		return detail.String()
	}

	fmt.Fprintf(&detail, "Node %s: active (---) to planned (+++) machine configuration. "+
		"The secrets known to Talos and config_diff_redact_paths are redacted.\n\n%s",
		node, truncateConfigDiff(diff, maxConfigDiffLines))

	return detail.String()
}
