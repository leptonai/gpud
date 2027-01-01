// SPDX-FileCopyrightText: Copyright (c) 2025 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package customplugins

import "strings"

// ConvertToComponentName converts the plugin name to a component name.
// It replaces all whitespace characters with underscores.
func ConvertToComponentName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return ""
	}

	name = strings.ReplaceAll(name, " ", "-")
	return name
}
