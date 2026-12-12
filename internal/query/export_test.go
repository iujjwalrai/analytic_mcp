//go:build integration

package query

import "context"

// RunUnvalidated runs sqlText the way Execute does but skips the validator, so tests
// can prove the layers behind it on their own.
func (e *Executor) RunUnvalidated(ctx context.Context, orgID, connID, sqlText string) (*Result, error) {
	db, err := e.source.DB(ctx, orgID, connID)
	if err != nil {
		return nil, err
	}
	res, err := e.run(ctx, db, sqlText, nil, false)
	if err != nil {
		return nil, e.mapError(ctx, connID, err, false)
	}
	return res, nil
}
