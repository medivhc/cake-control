package server

import (
	"net/http"

	apiv1 "github.com/medivhc/cake-control/api/v1"
)

var problemUnauthorized = apiv1.Problem{
	Type:   "https://cake-control.local/errors/unauthorized",
	Title:  "unauthorized",
	Status: http.StatusUnauthorized,
	Code:   "server.unauthorized",
	Detail: "missing or invalid bearer token",
}
