package fleet

import "github.com/aurimasniekis/go-spaceman/internal/store"

// instanceMayEndTx calls OnInstanceMayEnd after tx commits: something that kept an agent instance from having ended for
// good (a limit wait, an account switch, a relocation) has just ended (ADR-0123 §9.3). instanceID "" stands for every
// instance of the space.
func (svc *Service) instanceMayEndTx(tx *store.Tx, spaceID, instanceID string) {
	if svc.opts.OnInstanceMayEnd == nil {
		return
	}
	tx.AfterCommit(func() { svc.opts.OnInstanceMayEnd(spaceID, instanceID) })
}
