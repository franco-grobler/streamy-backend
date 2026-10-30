package hashers

// Limit bounds how many hashes run at once.
//
// Argon2id's cost is memory by design: each hash allocates its configured
// memory (64 MiB by default) for as long as it runs. Unbounded, a burst of
// logins or registrations is a burst of allocations that ends with the
// process killed for exceeding its memory limit, taking every other in-flight
// request with it — which is what a load test found. With the bound, a burst
// queues instead, and the cost of a login grows with the queue rather than
// the process failing.
//
// n <= 0 returns h unchanged.
func Limit(h Hasher, n int) Hasher {
	if n <= 0 {
		return h
	}

	return &limited{next: h, slots: make(chan struct{}, n)}
}

type limited struct {
	next  Hasher
	slots chan struct{}
}

func (l *limited) acquire() func() {
	l.slots <- struct{}{}
	return func() { <-l.slots }
}

// CreateHash implements Hasher.
func (l *limited) CreateHash(raw string) (string, error) {
	defer l.acquire()()
	return l.next.CreateHash(raw)
}

// CompareHashAndPassword implements Hasher. A comparison costs as much as a
// hash, so it takes a slot too; that includes the comparison against the
// placeholder hash for an unknown user, which keeps the two paths equal in
// time under load as well as at rest.
func (l *limited) CompareHashAndPassword(hash string, raw string) bool {
	defer l.acquire()()
	return l.next.CompareHashAndPassword(hash, raw)
}
