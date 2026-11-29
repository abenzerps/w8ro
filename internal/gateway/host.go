package gateway

import "net/http"

func loopbackAuthorities(port string) [3]string {
	return [3]string{
		"127.0.0.1:" + port,
		"localhost:" + port,
		"[::1]:" + port,
	}
}

func (s *Server) guardHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.hostAllowed(r.Host) || r.URL.IsAbs() || r.URL.Host != "" {
			writeOpenAIError(w, codePermissionDenied)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) hostAllowed(host string) bool {
	s.lifecycleMu.RLock()
	allowed := s.allowedHosts
	s.lifecycleMu.RUnlock()
	for _, authority := range allowed {
		if host == authority {
			return true
		}
	}
	return false
}
