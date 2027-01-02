package baseapp

import "fmt"

// readFailer is a multistore that keeps the first failed read of its working
// state. Code above a store can recover the panic of a failed read, so the
// panic alone does not tell whether the block is right.
type readFailer interface {
	// TakeReadFailure returns the failure and forgets it.
	TakeReadFailure() error
}

func (app *BaseApp) takeMachineFailure() error {
	if store, ok := app.cms.(readFailer); ok {
		return store.TakeReadFailure()
	}
	return nil
}

// SetMachineFailureHandler sets the function that FinalizeBlock calls when it
// refuses a block because this machine could not run it. The function has to
// end the process, and must not wait for the application.
func (app *BaseApp) SetMachineFailureHandler(handler func(error)) {
	app.onMachineFailure = handler
}

// refuseBlock drops the running block, so that it cannot be committed. The node
// runs it again after a restart. See spec/16-machine-failures.md.
func (app *BaseApp) refuseBlock(height int64, failure error) error {
	app.checkStateMu.Lock()
	app.deliverState = nil
	app.pendingABCICommit = false
	app.checkStateMu.Unlock()
	err := RestartError{Height: height, Reason: fmt.Sprintf("this machine could not run it: %v", failure)}
	app.logger.Error("Refused a block because of a machine failure. Repair the cause, then start the node again",
		"height", height, "err", failure)
	if app.onMachineFailure != nil {
		app.onMachineFailure(err)
	}
	return err
}
