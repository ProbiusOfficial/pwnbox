package main

type installIntegrationTransaction struct {
	applyFn    func() error
	rollbackFn func() error
	commitFn   func()
}

func (t *installIntegrationTransaction) apply() error {
	if t == nil || t.applyFn == nil {
		return nil
	}
	return t.applyFn()
}

func (t *installIntegrationTransaction) rollback() error {
	if t == nil || t.rollbackFn == nil {
		return nil
	}
	return t.rollbackFn()
}

func (t *installIntegrationTransaction) commit() {
	if t != nil && t.commitFn != nil {
		t.commitFn()
	}
}
