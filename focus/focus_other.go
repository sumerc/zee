//go:build !darwin

package focus

// frontmost is not implemented off macOS: Linux has no single API for it.
func frontmost() App { return App{} }
