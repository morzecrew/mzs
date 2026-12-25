package mzs

import (
	"mzs/internal/parser"
	"mzs/internal/resolve"
)

func init() { resolve.Hook = resolveNames }

// resolveNames is resolve.Hook: the compile pass of Compile, with a Recorder attached and
// nothing cached, published or run. It exists for the language server's references and
// rename, which must follow the compiler's scoping rules exactly rather than a copy of
// them (RFC 0019 §5).
func resolveNames(v any, name, src string) (res *resolve.Result) {
	in, ok := v.(*Interp)
	if !ok {
		return nil
	}
	in.ensureState()
	defer func() {
		// A compiler bug is Compile's to report, as an internal error; here it only
		// means there is no answer.
		if recover() != nil {
			res = nil
		}
	}()
	file, err := parser.Parse(name, src)
	if err != nil || file == nil {
		return nil
	}
	file.File = name
	rec := &resolve.Recorder{}
	_, cerr := in.compileRecorded(name, src, file, rec)
	rec.Errors = countErrors(cerr)
	return &rec.Result
}

// countErrors is how many errors err carries: compileRecorded joins several with
// errors.Join when recovery found more than one.
func countErrors(err error) int {
	if err == nil {
		return 0
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return len(j.Unwrap())
	}
	return 1
}
