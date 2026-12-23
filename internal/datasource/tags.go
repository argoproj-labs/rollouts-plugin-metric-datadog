package datasource

import "strings"

// JoinSearchQuery space-joins tags with an optional extra query (monitor/slo).
func JoinSearchQuery(tags []string, extra string) string {
	parts := make([]string, 0, len(tags)+1)
	parts = append(parts, tags...)
	if strings.TrimSpace(extra) != "" {
		parts = append(parts, strings.TrimSpace(extra))
	}
	return strings.Join(parts, " ")
}

// MergeScopeTags merges tags into the first {…} scope brace of a metric query,
// preserving any trailing `by {…}` grouping and function suffix. A query with no
// scope brace gets one appended after the metric name.
func MergeScopeTags(query string, tags []string) string {
	if len(tags) == 0 {
		return query
	}
	joined := strings.Join(tags, ",")

	open := strings.IndexByte(query, '{')
	if open >= 0 && isGroupingBrace(query, open) {
		open = -1
	}
	if open < 0 {
		at := metricNameEnd(query)
		return query[:at] + "{" + joined + "}" + query[at:]
	}
	close := strings.IndexByte(query[open:], '}')
	if close < 0 {
		// malformed; leave as-is rather than corrupt the query.
		return query
	}
	close += open

	inner := strings.TrimSpace(query[open+1 : close])
	var merged string
	if inner == "" || inner == "*" {
		merged = joined
	} else {
		merged = inner + "," + joined
	}
	return query[:open+1] + merged + query[close:]
}

// isGroupingBrace reports whether the brace at open starts a `by {…}`
// grouping clause rather than a scope.
func isGroupingBrace(query string, open int) bool {
	before := strings.TrimRight(query[:open], " ")
	if !strings.HasSuffix(before, "by") {
		return false
	}
	rest := before[:len(before)-len("by")]
	return rest == "" || rest[len(rest)-1] == ' '
}

// metricNameEnd returns the index just after the metric name, where a missing
// scope brace belongs: before a `.as_count()`-style suffix or a `by {…}`
// clause. If no metric name can be found, it returns len(query).
func metricNameEnd(query string) int {
	start := strings.IndexByte(query, ':') + 1 // 0 when there is no aggregator
	end := start
	for end < len(query) && isMetricNameChar(query[end]) {
		end++
	}
	if end < len(query) && query[end] == '(' {
		// The last dotted segment is a function such as as_count.
		dot := strings.LastIndexByte(query[start:end], '.')
		if dot < 0 {
			return len(query)
		}
		end = start + dot
	}
	if end == start {
		return len(query)
	}
	return end
}

func isMetricNameChar(c byte) bool {
	return c == '_' || c == '.' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}
