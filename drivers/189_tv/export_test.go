package _189_tv

import "time"

// The QR sign-in tests in driver_test.go poll every 20 ms.
func init() { qrPollInterval = 20 * time.Millisecond }
