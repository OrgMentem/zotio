// Copyright 2026 OrgMentem and contributors. Licensed under MIT. See LICENSE.

package config

// InlineKeyIgnored reports whether the config file holds an API key that the
// credentials file overrode. The key is not in use, and the next save of the
// config removes it from the file.
func (c *Config) InlineKeyIgnored() bool {
	return c != nil && c.inlineKeyIgnored
}
