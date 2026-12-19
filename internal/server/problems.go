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

var problemRevoked = apiv1.Problem{
	Type:   "https://cake-control.local/errors/client-revoked",
	Title:  "client certificate revoked",
	Status: http.StatusForbidden,
	Code:   "auth.client_revoked",
	Detail: "client certificate is revoked or not covered by the configured CRL",
}

var problemForbidden = apiv1.Problem{
	Type:   "https://cake-control.local/errors/rbac-forbidden",
	Title:  "forbidden",
	Status: http.StatusForbidden,
	Code:   "auth.rbac_forbidden",
	Detail: "client identity is not allowed to perform this action on this path",
}
