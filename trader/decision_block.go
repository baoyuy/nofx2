package trader

import "errors"

type tradeActionBlockedError struct {
	cause error
}

func (e *tradeActionBlockedError) Error() string { return e.cause.Error() }
func (e *tradeActionBlockedError) Unwrap() error { return e.cause }

func markTradeActionBlocked(err error) error {
	if err == nil {
		return nil
	}
	var blocked *tradeActionBlockedError
	if errors.As(err, &blocked) {
		return err
	}
	return &tradeActionBlockedError{cause: err}
}

func isTradeActionBlocked(err error) bool {
	var blocked *tradeActionBlockedError
	return errors.As(err, &blocked)
}
