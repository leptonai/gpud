// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"

	"github.com/gin-gonic/gin"

	_ "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/errdefs"
	pkgmachineinfo "github.com/leptonai/gpud/pkg/machine-info"
)

const URLPathMachineInfo = "/machine-info"

// machineInfo godoc
// @Summary Get machine information
// @Description Returns detailed information about the machine including hardware specifications
// @ID getMachineInfo
// @Tags machine
// @Produce json
// @Success 200 {object} v1.MachineInfo "Machine information"
// @Failure 404 {object} map[string]interface{} "GPUd instance not found"
// @Failure 500 {object} map[string]interface{} "Internal server error"
// @Router /machine-info [get]
func (g *globalHandler) machineInfo(c *gin.Context) {
	if g.gpudInstance == nil {
		c.JSON(http.StatusNotFound, gin.H{"code": errdefs.ErrNotFound, "message": "gpud instance not found"})
		return
	}

	info, err := pkgmachineinfo.GetMachineInfoWithContainerd(g.gpudInstance.NVMLInstance, g.gpudInstance.Containerd)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": errdefs.ErrUnknown, "message": "failed to get machine info: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, info)
}
