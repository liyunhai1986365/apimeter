package router

import (
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/gin-gonic/gin"
)

func registerSandBatchRoutes(router *gin.Engine) {
	batches := router.Group("/v2/batches", middleware.RouteTag("relay"), middleware.TokenAuth())
	batches.POST("", controller.CreateSandBatch)
	batches.GET("/:batch_id", controller.GetSandBatch)
	batches.GET("/:batch_id/result", controller.DownloadSandBatch)
}
