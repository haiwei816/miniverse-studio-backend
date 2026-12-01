package gamebackend

import "time"

const maxPlatformAuthEntries = 10000

// Both dimensions are charged before any password derivation or database work.
// The maps never evict live quotas to make room for attacker-chosen identities.
func (s *Service) allowAuthLimit(ipKey, userKey string, ipQuota, userQuota int, now time.Time) bool {
	s.rate.authMu.Lock()
	defer s.rate.authMu.Unlock()
	if !now.Before(s.rate.nextAuthSweep) {
		for key, v := range s.rate.authLimits {
			if now.Sub(v.start) >= time.Minute {
				delete(s.rate.authLimits, key)
			}
		}
		s.rate.nextAuthSweep = now.Add(time.Minute)
	}
	keys := [2]string{ipKey, userKey}
	quotas := [2]int{ipQuota, userQuota}
	values := [2]bucket{}
	missing := 0
	for i, key := range keys {
		v, exists := s.rate.authLimits[key]
		if !exists {
			missing++
		}
		if !exists || now.Sub(v.start) >= time.Minute {
			v = bucket{start: now}
		}
		if v.n >= quotas[i] {
			return false
		}
		values[i] = v
	}
	if len(s.rate.authLimits)+missing > maxPlatformAuthEntries {
		return false
	}
	for i, key := range keys {
		v := values[i]
		v.n++
		s.rate.authLimits[key] = v
	}
	return true
}

func (s *Service) allowPlatformAuth(ip, username string, now time.Time) bool {
	return s.allowAuthLimit("ip:"+ip, "user:"+username, 30, 10, now)
}

func (s *Service) allowGMAuth(ip, username string, now time.Time) bool {
	return s.allowAuthLimit("gm-ip:"+ip, "gm-user:"+username, 30, 15, now)
}

func (s *Service) platformPasswordHash(password, salt string) (string, error) {
	select {
	case s.rate.authHashes <- struct{}{}:
		defer func() { <-s.rate.authHashes }()
		return passwordHash(password, salt), nil
	default:
		return "", bad(503, "auth_busy")
	}
}
