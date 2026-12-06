package runtime

import (
	"cmp"
	"slices"

	"github.com/gosolu/react"
)

// SortTools returns a copy of tools ordered deterministically by tool name
// (locale-independent UTF-8 byte order) to keep serialized tool catalogs KV-cache-stable.
func SortTools(tools []react.Tool) []react.Tool {
	if len(tools) <= 1 {
		return slices.Clone(tools)
	}
	out := slices.Clone(tools)
	slices.SortFunc(out, func(a, b react.Tool) int {
		return cmp.Compare(a.Spec().Name, b.Spec().Name)
	})
	return out
}

// SortToolSpecs returns a slice of ToolSpecs ordered deterministically by tool name.
// If specs is already sorted, it returns specs directly to avoid unnecessary allocation.
func SortToolSpecs(specs []react.ToolSpec) []react.ToolSpec {
	if len(specs) <= 1 {
		return specs
	}
	if slices.IsSortedFunc(specs, func(a, b react.ToolSpec) int {
		return cmp.Compare(a.Name, b.Name)
	}) {
		return specs
	}
	out := slices.Clone(specs)
	slices.SortFunc(out, func(a, b react.ToolSpec) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}
