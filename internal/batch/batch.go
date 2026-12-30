// Package batch runs a bounded batch of independent operations. A failed batch
// stops later batches; in-flight operations are awaited rather than abandoned.
package batch

import (
	"context"
	"errors"
	"sync"
)

const Default = 5
const Max = 20

func Run(ctx context.Context, count, limit int, fn func(int) error) error {
	if limit < 1 || limit > Max {
		return errors.New("parallelism must be between 1 and 20")
	}
	for first := 0; first < count; first += limit {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(first+limit, count)
		if end-first == 1 {
			if err := fn(first); err != nil {
				return err
			}
			continue
		}
		var wg sync.WaitGroup
		errs := make([]error, end-first)
		for i := first; i < end; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if err := ctx.Err(); err != nil {
					errs[i-first] = err
					return
				}
				errs[i-first] = fn(i)
			}(i)
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			return err
		}
	}
	return ctx.Err()
}
