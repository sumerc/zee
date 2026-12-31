package desktop

/*
#cgo LDFLAGS: -framework Cocoa
void zeeDragPanel(int show);
*/
import "C"

func showDragPanel() { C.zeeDragPanel(1) }
func hideDragPanel() { C.zeeDragPanel(0) }
