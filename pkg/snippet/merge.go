package snippet

// MergeTopLevel merges src into dst key by key at the top level, the
// rule realm snippets are combined with:
//
//   - a key dst does not have is added with src's value;
//   - when both values are arrays, src's elements are appended to
//     dst's (no de-duplication);
//   - any other value replaces dst's, whatever the two types are: a
//     nested object is replaced whole, never merged, and null
//     replaces too.
//
// dst is modified in place; src's values are shared, not copied.
func MergeTopLevel(dst, src map[string]any) {
	for k, sv := range src {
		dv, ok := dst[k]
		if !ok {
			dst[k] = sv
			continue
		}
		da, dIsArr := dv.([]any)
		sa, sIsArr := sv.([]any)
		if dIsArr && sIsArr {
			merged := make([]any, 0, len(da)+len(sa))
			merged = append(merged, da...)
			dst[k] = append(merged, sa...)
			continue
		}
		dst[k] = sv
	}
}
