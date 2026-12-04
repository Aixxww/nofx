package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// The beginner onboarding flow used to auto-create a Claw402 fee wallet and
// a default paid model. That payment channel was removed in P2: users now
// configure their own AI provider API key in Settings. These endpoints are
// kept registered so older clients get a clear explanation instead of a 404.
func onboardingRemoved(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusGone, gin.H{
		"error": "The Claw402 wallet onboarding was removed. Configure your own AI model API key in Settings to get started.",
	})
}

func (s *Server) handleBeginnerOnboarding(c *gin.Context) {
	onboardingRemoved(c)
}

func (s *Server) handleCurrentBeginnerWallet(c *gin.Context) {
	onboardingRemoved(c)
}
