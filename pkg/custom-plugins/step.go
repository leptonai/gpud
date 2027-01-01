// SPDX-FileCopyrightText: Copyright (c) 2025 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package customplugins

// Validate validates the plugin step.
func (st *Step) Validate() error {
	if st.Name == "" {
		return ErrStepNameRequired
	}

	switch {
	case st.RunBashScript != nil:
		return st.RunBashScript.Validate()

	default:
		return ErrMissingPluginStep
	}
}
