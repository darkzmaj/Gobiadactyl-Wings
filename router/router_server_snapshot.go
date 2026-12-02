package router

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/pterodactyl/wings/router/middleware"
)

// getServerSnapshots reports the node policy for this server and its stored snapshots.
func getServerSnapshots(c *gin.Context) {
	s := ExtractServer(c)
	c.JSON(http.StatusOK, s.SnapshotStatus(c.Query("verify") == "1"))
}

// postServerSnapshot builds a snapshot of the stopped server. The build runs in the background (it takes tens of
// seconds to minutes); poll GET /snapshots for the result. Only servers listed in the node configuration qualify.
func postServerSnapshot(c *gin.Context) {
	s := ExtractServer(c)
	if _, ok := s.SnapshotPolicy(); !ok {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "snapshots are not enabled for this server on this node"})
		return
	}
	go func() {
		if _, err := s.BuildSnapshot(s.Context()); err != nil {
			s.Log().WithError(err).Error("snapshot build failed")
		}
	}()
	c.Status(http.StatusAccepted)
}

// deleteServerSnapshot removes one snapshot of a stopped server.
func deleteServerSnapshot(c *gin.Context) {
	s := ExtractServer(c)
	if err := s.DeleteSnapshot(c.Param("snapshot")); err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}
