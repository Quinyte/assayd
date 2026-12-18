// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	kindClusterLabel = "io.x-k8s.kind.cluster"
	kindRoleLabel    = "io.x-k8s.kind.role"
	ownerDestination = "/a3-floor-owner"
)

var containerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (r runner) ownerFile() string { return filepath.Join(r.workdir, "owner-token") }

func (r runner) writeKindConfig() (string, error) {
	if err := os.WriteFile(r.ownerFile(), []byte(r.name+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write private kind owner token: %w", err)
	}
	// The daemon must see the private directory at this same canonical path.
	// In kind v0.31.0 the Docker provider carries extraMounts to --volume.
	config := fmt.Sprintf(`kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
- role: control-plane
  extraMounts:
  - hostPath: %q
    containerPath: %q
    readOnly: true
`, r.ownerFile(), ownerDestination)
	path := filepath.Join(r.workdir, "kind.yaml")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		return "", fmt.Errorf("write private kind config: %w", err)
	}
	return path, nil
}

func (r runner) nodeIDs(ctx context.Context) ([]string, error) {
	out, err := r.command(ctx, readTimeout, r.docker, "container", "ls", "--all", "--quiet", "--no-trunc", "--filter", "label="+kindClusterLabel+"="+r.name)
	if err != nil {
		return nil, fmt.Errorf("list kind cluster containers for %s: %w", r.name, err)
	}
	ids := strings.Fields(string(out))
	seen := make(map[string]bool)
	for _, id := range ids {
		if !containerID.MatchString(id) || seen[id] {
			return nil, fmt.Errorf("invalid container ID list for kind cluster %s", r.name)
		}
		seen[id] = true
	}
	return ids, nil
}

// Return every unambiguous ownership observation, including on a partial
// inspection failure. Only a nil error authorizes use of the complete set.
func (r runner) ownedNodes(ctx context.Context) ([]string, error) {
	ids, err := r.nodeIDs(ctx)
	if err != nil || len(ids) == 0 {
		return ids, err
	}
	out, err := r.command(ctx, readTimeout, r.docker, append([]string{"container", "inspect"}, ids...)...)
	var inspectErr error
	if err != nil {
		inspectErr = fmt.Errorf("inspect kind cluster containers for %s: %w", r.name, err)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() <= 0 {
			return nil, inspectErr
		}
		// Docker can flush a complete JSON array of successful records,
		// then exit nonzero because another lookup failed. Those records
		// carry observations, not authority to delete a partial set.
	}
	var records []jsontext.Value
	unverified := fmt.Errorf("unverified kind cluster ownership for %s", r.name)
	if err := json.Unmarshal(out, &records); err != nil {
		return nil, errors.Join(inspectErr, unverified)
	}
	counts := make(map[string]int, len(ids))
	for _, id := range ids {
		counts[id] = 0
	}
	verified := make(map[string]bool, len(ids))
	for _, record := range records {
		// Count ID claims even from records with invalid ownership fields;
		// neither record may attest to a duplicated ID.
		var header struct {
			ID string `json:"Id"`
		}
		if err := json.Unmarshal(record, &header); err != nil {
			continue
		}
		if _, listed := counts[header.ID]; !listed {
			continue
		}
		counts[header.ID]++
		if counts[header.ID] == 1 && r.ownsKindNode(record) {
			verified[header.ID] = true
		}
	}
	var observed []string
	for _, id := range ids {
		if counts[id] == 1 && verified[id] {
			observed = append(observed, id)
		}
	}
	if inspectErr != nil {
		return observed, inspectErr
	}
	if len(observed) != len(ids) || len(records) != len(ids) {
		return observed, unverified
	}
	return observed, nil
}

func (r runner) ownsKindNode(record []byte) bool {
	var node struct {
		Config struct {
			Labels map[string]string
		}
		Mounts []struct {
			Type, Source, Destination string
			RW                        *bool
		}
	}
	if err := json.Unmarshal(record, &node); err != nil {
		return false
	}
	labels := node.Config.Labels
	if labels[kindClusterLabel] != r.name || labels[kindRoleLabel] != "control-plane" {
		return false
	}
	matches := 0
	for _, mount := range node.Mounts {
		if mount.Destination == ownerDestination {
			if mount.Type != "bind" || mount.Source != r.ownerFile() || mount.RW == nil || *mount.RW {
				return false
			}
			matches++
		}
	}
	return matches == 1
}

// A label query cannot prove that a node whose label disappeared is gone.
// Check each distinct ID independently within one bounded proof window.
func (r runner) proveKindNodesAbsent(ctx context.Context, ids []string) error {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	slices.Sort(ids)
	var err error
	for _, id := range slices.Compact(ids) {
		out, probeErr := r.command(ctx, readTimeout, r.docker,
			"container", "ls", "--all", "--quiet", "--no-trunc", "--filter", "id="+id)
		if probeErr != nil {
			err = errors.Join(err, fmt.Errorf("verify absence of owned kind node %s: %w", id, probeErr))
		} else if len(bytes.TrimSpace(out)) != 0 {
			err = errors.Join(err, fmt.Errorf("verify absence of owned kind node %s: still listed", id))
		}
	}
	return err
}

// Return ownership observations even if set verification, removal, or label
// proof fails. A partial set never grants removal authority.
func (r runner) deleteOwnedCluster(ctx context.Context) ([]string, error) {
	ids, err := r.ownedNodes(ctx)
	if err != nil || len(ids) == 0 {
		return ids, err
	}
	// Match the kind Docker provider's force + anonymous-volume removal, but
	// pass only the inspected immutable IDs, never names or a fresh selector.
	if _, err := r.command(ctx, 90*time.Second, r.docker, append([]string{"container", "rm", "--force", "--volumes"}, ids...)...); err != nil {
		return ids, fmt.Errorf("delete owned kind cluster %s: %w", r.name, err)
	}
	remaining, err := r.nodeIDs(ctx)
	if err != nil {
		return ids, fmt.Errorf("verify cleanup of owned kind cluster %s: %w", r.name, err)
	}
	if len(remaining) != 0 {
		return ids, fmt.Errorf("owned kind cluster still exists or name was reused: %s", r.name)
	}
	return ids, nil
}
