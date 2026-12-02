package realtime

import "context"

// PickInstance selects the least-loaded Running remote roomserver instance
// advertising a non-empty InternalURL in Redis heartbeats.
func PickInstance(ctx context.Context, reg *Registry, selfID string) (InstanceInfo, bool) {
	if reg == nil {
		return InstanceInfo{}, false
	}
	instances := reg.ListInstances(ctx)
	var best InstanceInfo
	found := false
	for _, inst := range instances {
		if inst.InstanceID == "" || inst.InstanceID == selfID {
			continue
		}
		if inst.State != StateRunning || inst.InternalURL == "" {
			continue
		}
		if !found || inst.ActiveRooms < best.ActiveRooms {
			best = inst
			found = true
		}
	}
	return best, found
}
