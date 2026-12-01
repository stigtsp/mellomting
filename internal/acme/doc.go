// Package acme obtains and renews the TLS certificates Mellomting serves,
// using ACME HTTP-01 against a CA such as Let's Encrypt. It is opt-in
// (tls.acme) and exists so an operator without a reverse proxy can still
// serve HTTPS; an external Caddy or nginx remains the strongest profile.
//
// This file set holds the port-80 side: the handler that answers pending
// challenges, serves robots.txt and redirects browsers to HTTPS. It is a
// separate handler from the ingress mux so that no API route is reachable
// over plain HTTP.
package acme
