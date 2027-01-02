package activity

import "context"

// Once classifies a picture that is not the screen of this moment, such as an
// old one, without what c remembers of the last: neither is the answer taken
// from there, nor is it remembered.
func Once(ctx context.Context, c Classifier, f Frame) (Result, error) {
	if l, ok := c.(*classifier); ok {
		seen, last := l.seen, l.last
		l.seen = nil
		defer func() { l.seen, l.last = seen, last }()
	}
	return c.Classify(ctx, f)
}
