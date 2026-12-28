// SPDX-License-Identifier:Apache-2.0

package vtysh

import (
	"encoding/json"
	"fmt"

	"github.com/metallb/frr-k8s/internal/frr"
)

// GetBGPNeighbors fetches neighbors in one bulk query for the VRFs in the inventory.
func GetBGPNeighbors(frrCli Cli) (map[string][]*frr.Neighbor, error) {
	vrfs, err := VRFs(frrCli)
	if err != nil {
		return nil, err
	}
	neighbors := make(map[string][]*frr.Neighbor, len(vrfs))
	if len(vrfs) == 0 {
		return neighbors, nil
	}

	response, err := frrCli("show bgp vrf all neighbors json")
	if err != nil {
		return nil, err
	}

	var rawByVRF map[string]json.RawMessage
	if err := json.Unmarshal([]byte(response), &rawByVRF); err != nil {
		return nil, fmt.Errorf("parsing BGP neighbors by VRF: %w", err)
	}

	// The status controller treats missing peers as deleted. Reject an
	// incomplete snapshot instead of reporting an omitted VRF as empty.
	for _, vrf := range vrfs {
		rawPeers, ok := rawByVRF[vrf]
		if !ok {
			// FRR omits VRFs without a BGP instance from the bulk response.
			// The inventory can also become stale if a reload removes the
			// instance between our two queries. Confirm the VRF directly
			// before treating it as empty.
			response, err := frrCli(fmt.Sprintf("show bgp vrf %s neighbors json", vrf))
			if err != nil {
				return nil, fmt.Errorf("fetching BGP neighbors for VRF %q: %w", vrf, err)
			}
			rawPeers = json.RawMessage(response)
		}
		peers, err := frr.ParseNeighbours(string(rawPeers))
		if err != nil {
			return nil, fmt.Errorf("parsing BGP neighbors for VRF %q: %w", vrf, err)
		}
		neighbors[vrf] = peers
	}
	return neighbors, nil
}
