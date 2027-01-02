package remote

import "snoopy/internal/camera/activity"

// JPEG returns the screen as it would be sent, without sending it.
func JPEG(f activity.Frame, w, h int) ([]byte, error) {
	b, _, err := encode(f, w, h)
	return b, err
}
