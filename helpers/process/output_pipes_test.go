//go:build !integration

package process

import (
	"errors"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWaitDelayResult(t *testing.T) {
	exitErr := &exec.ExitError{}
	copyErr := errors.New("copy failed")

	tests := map[string]struct {
		expired      bool
		err, copyErr error
		wantNil      bool
		wantIs       []error
		wantNotIs    []error
	}{
		"not expired, success": {
			wantNil: true,
		},
		"not expired, copy error": {
			copyErr:   copyErr,
			wantIs:    []error{copyErr},
			wantNotIs: []error{exec.ErrWaitDelay},
		},
		"not expired, exit error wins over copy error": {
			err:       exitErr,
			copyErr:   copyErr,
			wantIs:    []error{exitErr},
			wantNotIs: []error{copyErr, exec.ErrWaitDelay},
		},
		"expired after exit 0": {
			expired: true,
			wantIs:  []error{exec.ErrWaitDelay},
		},
		"expired after non-zero exit": {
			expired: true,
			err:     exitErr,
			wantIs:  []error{exitErr, exec.ErrWaitDelay},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := waitDelayResult(tt.expired, tt.err, tt.copyErr)
			if tt.wantNil {
				assert.NoError(t, err)
			}
			for _, target := range tt.wantIs {
				assert.ErrorIs(t, err, target)
			}
			for _, target := range tt.wantNotIs {
				assert.NotErrorIs(t, err, target)
			}
		})
	}
}
