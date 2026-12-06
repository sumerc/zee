//go:build !darwin

package overlay

func show()                                            {}
func hide()                                            {}
func run()                                             {}
func setState(string, float64, float64, float64, bool) {}
func pushLevel(float32)                                {}
func setTag(string, float64, float64, float64)         {}
func setMode(string)                                   {}
