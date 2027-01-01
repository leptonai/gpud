// SPDX-FileCopyrightText: Copyright (c) 2025 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1

type NotificationType string

const (
	NotificationTypeShutdown NotificationType = "shutdown"
	NotificationTypeStartup  NotificationType = "startup"
)

type NotificationRequest struct {
	ID   string           `json:"id"`
	Type NotificationType `json:"type"`
}

type NotificationResponse struct {
	Error  string `json:"error"`
	Status string `json:"status"`
}
