package v1

import (
	"oneimg/backend/services"

	"github.com/gin-gonic/gin"
)

type Server struct {
	services   *services.Services
	limiter    *rateLimiter
	loginDelay *loginDelay
}

func NewServer(services *services.Services) *Server {
	limiter := newRateLimiter(defaultRatePolicies)
	return &Server{services: services, limiter: limiter, loginDelay: newLoginDelay(limiter)}
}

// svc binds database access to the request's context.
func (s *Server) svc(c *gin.Context) *services.Services {
	return s.services.WithContext(c.Request.Context())
}
