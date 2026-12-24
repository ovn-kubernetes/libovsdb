// SPDX-FileCopyrightText: Copyright The libovsdb Contributors
// SPDX-License-Identifier: Apache-2.0

package modelgen

type options struct {
	dryRun bool
	header string
}

type Option func(o *options) error

func newOptions(opts ...Option) (*options, error) {
	o := &options{}
	for _, opt := range opts {
		if err := opt(o); err != nil {
			return nil, err
		}
	}
	return o, nil
}

// WithGoHeader prepends a header written as Go comments to the generated source.
func WithGoHeader(header string) Option {
	return func(o *options) error {
		o.header = header
		return nil
	}
}

func WithDryRun() Option {
	return func(o *options) error {
		o.dryRun = true
		return nil
	}
}
