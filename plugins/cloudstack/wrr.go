package cloudstack

import "sync"

// maxAnswers caps the number of addresses returned in one answer.
const maxAnswers = 8

// wrr is a smooth weighted round-robin selector (the nginx algorithm). Each
// call to order returns all items, the first being the next pick; over many
// calls the first position is chosen in proportion to weight.
type wrr struct {
	mu      sync.Mutex
	current map[string]int
}

func weightOf(w int) int {
	if w <= 0 {
		return 1
	}
	return w
}

// order returns the indexes of items (by ids/weights) in answer order.
func (r *wrr) order(ids []string, weights []int) []int {
	n := len(ids)
	out := make([]int, 0, n)
	if n == 0 {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil {
		r.current = map[string]int{}
	}
	live := make(map[string]struct{}, n)
	total := 0
	best := 0
	for i, id := range ids {
		w := weightOf(weights[i])
		total += w
		r.current[id] += w
		live[id] = struct{}{}
		if r.current[id] > r.current[ids[best]] {
			best = i
		}
	}
	for id := range r.current { // forget instances that went away
		if _, ok := live[id]; !ok {
			delete(r.current, id)
		}
	}
	r.current[ids[best]] -= total

	// Remaining positions: the other instances in descending current order,
	// so the tail also rotates with the weights. Stable for equal values.
	rest := make([]int, 0, n-1)
	for i := range ids {
		if i != best {
			rest = append(rest, i)
		}
	}
	for i := 1; i < len(rest); i++ { // insertion sort, n is tiny
		for j := i; j > 0 && r.current[ids[rest[j]]] > r.current[ids[rest[j-1]]]; j-- {
			rest[j], rest[j-1] = rest[j-1], rest[j]
		}
	}
	return append(append(out, best), rest...)
}
