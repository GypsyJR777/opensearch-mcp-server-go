// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package analytics

import (
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"strings"

	"opensearch-mcp-server-go/internal/conv"
)

type vector map[string]float64
type trace struct {
	id       string
	patterns []string
	v        vector
}

func traces(rows []any) []trace {
	var out []trace
	byID := map[string]int{}
	for _, v := range rows {
		r := conv.List(v)
		if len(r) < 2 {
			continue
		}
		id, pattern := conv.Plain(r[0]), simplify(conv.Plain(r[1]))
		i, ok := byID[id]
		if !ok {
			i = len(out)
			byID[id] = i
			out = append(out, trace{id: id})
		}
		if !slices.Contains(out[i].patterns, pattern) {
			out[i].patterns = append(out[i].patterns, pattern)
		}
	}
	return out
}

func dot(a, b vector) float64 {
	if len(a) > len(b) {
		a, b = b, a
	}
	var sum float64
	for k, x := range a {
		sum += x * b[k]
	}
	return sum
}

func vectorize(data []trace, base vector) vector {
	counts := vector{}
	for _, t := range data {
		for _, k := range t.patterns {
			counts[k]++
		}
	}
	for i, t := range data {
		v := vector{}
		for _, k := range t.patterns {
			v[k] = .5 / (1 + counts[k]/float64(len(data)))
			if base != nil && base[k] == 0 {
				v[k] += .5
			}
		}
		norm := math.Sqrt(dot(v, v))
		for k := range v {
			v[k] /= norm
		}
		data[i].v = v
	}
	return counts
}

func similar(t trace, others []trace) bool {
	for _, other := range others {
		if dot(t.v, other.v) > .5 {
			return true
		}
	}
	return false
}

func compareTraces(base, sel []trace) (conv.Object, error) {
	for _, set := range [][]trace{base, sel} {
		for _, t := range set {
			if t.id == "" {
				return nil, errors.New("Trace ID cannot be null or empty")
			}
		}
	}
	counts := vectorize(base, nil)
	vectorize(sel, counts)
	normal, exceptional := conv.Object{}, conv.Object{}
	reps := representatives(base)
	for _, t := range reps {
		normal[t.id] = strings.Join(t.patterns, " -> ")
	}
	for _, t := range representatives(sel) {
		if !similar(t, reps) {
			exceptional[t.id] = strings.Join(t.patterns, " -> ")
		}
	}
	return conv.Object{"BASE": normal, "EXCEPTIONAL": exceptional}, nil
}

func representatives(data []trace) []trace {
	if len(data) <= 1000 {
		return hierarchical(data)
	}
	var out []trace
	for _, group := range kmeans(data, (len(data)+499)/500) {
		if len(group) <= 500 {
			out = append(out, hierarchical(group)...)
			continue
		}
		var kept []trace
		for part := range slices.Chunk(group, 500) {
			for _, t := range hierarchical(part) {
				if !similar(t, kept) {
					kept = append(kept, t)
				}
			}
		}
		out = append(out, kept...)
	}
	return out
}

// Complete linkage on cosine distances. A nearest-neighbor chain avoids
// rescanning every pair after each merge.
func hierarchical(data []trace) []trace {
	n := len(data)
	if n < 2 {
		return data
	}
	dist := make([]float64, n*n)
	groups := make([][]int, n)
	for i, t := range data {
		groups[i] = []int{i}
		for j := 0; j < i; j++ {
			d := max(0, 1-dot(t.v, data[j].v))
			dist[i*n+j] = d
			dist[j*n+i] = d
		}
	}
	var chain []int
	var out []trace
	for {
		if len(chain) == 0 {
			for i, g := range groups {
				if len(g) > 0 {
					chain = append(chain, i)
					break
				}
			}
		}
		if len(chain) == 0 {
			break
		}
		i := chain[len(chain)-1]
		nearest, d := -1, math.Inf(1)
		if len(chain) > 1 {
			nearest = chain[len(chain)-2]
			d = dist[i*n+nearest]
		}
		for j, g := range groups {
			if len(g) > 0 && j != i && dist[i*n+j] < d {
				nearest, d = j, dist[i*n+j]
			}
		}
		if d > .5 {
			// The medoid minimizes summed cosine distance to the other samples.
			sum := vector{}
			for _, j := range groups[i] {
				for k, x := range data[j].v {
					sum[k] += x
				}
			}
			best, score := n, -1.0
			for _, j := range groups[i] {
				if x := dot(data[j].v, sum); x > score || x == score && j < best {
					best, score = j, x
				}
			}
			out = append(out, data[best])
			groups[i] = nil
			chain = chain[:len(chain)-1]
			continue
		}
		if len(chain) < 2 || nearest != chain[len(chain)-2] {
			chain = append(chain, nearest)
			continue
		}
		chain = chain[:len(chain)-2]
		groups[i] = append(groups[i], groups[nearest]...)
		groups[nearest] = nil
		for j, g := range groups {
			if j != i && len(g) > 0 {
				d = max(dist[i*n+j], dist[nearest*n+j])
				dist[i*n+j] = d
				dist[j*n+i] = d
			}
		}
	}
	return out
}

// K-means++ on unit-length vectors, before complete-linkage clustering.
func kmeans(data []trace, k int) [][]trace {
	centers := []vector{data[rand.IntN(len(data))].v}
	distances := make([]float64, len(data))
	for len(centers) < k {
		sum := 0.0
		for i, t := range data {
			d := max(0, 2-2*dot(t.v, centers[len(centers)-1]))
			if len(centers) == 1 || d < distances[i] {
				distances[i] = d
			}
			sum += distances[i]
		}
		if sum < 1e-12 {
			break
		}
		r := rand.Float64() * sum
		idx := 0
		for i, d := range distances {
			r -= d
			if r <= 0 {
				idx = i
				break
			}
		}
		centers = append(centers, data[idx].v)
	}
	labels := make([]int, len(data))
	var groups [][]trace
	for iteration := 0; iteration < 300; iteration++ {
		groups = make([][]trace, len(centers))
		changed := false
		norms := make([]float64, len(centers))
		for i, v := range centers {
			norms[i] = dot(v, v)
		}
		for i, t := range data {
			best, d := 0, math.Inf(1)
			for j, v := range centers {
				if x := 1 + norms[j] - 2*dot(v, t.v); x < d {
					d, best = x, j
				}
			}
			if labels[i] != best {
				changed = true
			}
			labels[i] = best
			groups[best] = append(groups[best], t)
		}
		if !changed {
			break
		}
		for i, g := range groups {
			if len(g) == 0 {
				continue
			}
			v := vector{}
			for _, t := range g {
				for key, x := range t.v {
					v[key] += x / float64(len(g))
				}
			}
			centers[i] = v
		}
	}
	return groups
}
