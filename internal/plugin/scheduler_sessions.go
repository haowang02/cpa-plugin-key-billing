package plugin

import (
	"container/list"
	"time"
)

const maxSessionBindings = 65536

type sessionBindingKey struct{ Scope, Pool, Session string }

type sessionBinding struct {
	Key       sessionBindingKey
	AuthID    string
	ExpiresAt time.Time
}

type sessionBindings struct {
	ttl   time.Duration
	byKey map[sessionBindingKey]*list.Element
	order list.List
}

func sessionIdentity(source, id string) string {
	if id == "" || len(source)+1+len(id) > 512 {
		return ""
	}
	return source + "\x00" + id
}

func schedulerSessionIDs(metadata map[string]any) (session, parent string) {
	const canonical = "canonical_session_id"
	if id := metadataString(metadata, canonical); id != "" {
		return sessionIdentity(canonical, id), sessionIdentity(canonical, metadataString(metadata, "parent_session_id"))
	}
	for _, source := range []string{"execution_session_id", "derived_session_id"} {
		if id := metadataString(metadata, source); id != "" {
			return sessionIdentity(source, id), ""
		}
	}
	return "", ""
}

// A parent can seed a new binding. Only the current session is ever refreshed.
func (s *sessionBindings) lookup(scope, pool string, metadata map[string]any, now time.Time) (sessionBindingKey, string) {
	if s.ttl == 0 {
		return sessionBindingKey{}, ""
	}
	for tail := s.order.Back(); tail != nil; tail = s.order.Back() {
		if now.Before(tail.Value.(*sessionBinding).ExpiresAt) {
			break
		}
		s.remove(tail)
	}

	session, parent := schedulerSessionIDs(metadata)
	if session == "" {
		return sessionBindingKey{}, ""
	}
	key := sessionBindingKey{scope, pool, session}
	id := s.credential(key, now)
	if id == "" && parent != "" && parent != session {
		id = s.credential(sessionBindingKey{scope, pool, parent}, now)
	}
	return key, id
}

func (s *sessionBindings) credential(key sessionBindingKey, now time.Time) string {
	if element := s.byKey[key]; element != nil {
		binding := element.Value.(*sessionBinding)
		if now.Before(binding.ExpiresAt) {
			return binding.AuthID
		}
		s.remove(element)
	}
	return ""
}

func (s *sessionBindings) bind(key sessionBindingKey, id string, now time.Time) {
	if element := s.byKey[key]; element != nil {
		binding := element.Value.(*sessionBinding)
		binding.AuthID = id
		binding.ExpiresAt = now.Add(s.ttl)
		s.order.MoveToFront(element)
		return
	}
	if s.byKey == nil {
		s.byKey = make(map[sessionBindingKey]*list.Element)
	}
	if len(s.byKey) >= maxSessionBindings {
		s.remove(s.order.Back())
	}
	s.byKey[key] = s.order.PushFront(&sessionBinding{key, id, now.Add(s.ttl)})
}

func (s *sessionBindings) remove(element *list.Element) {
	delete(s.byKey, element.Value.(*sessionBinding).Key)
	s.order.Remove(element)
}
