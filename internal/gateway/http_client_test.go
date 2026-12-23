package gateway_test

import "net/http"

// testTransport carries the requests of this package's tests. It is not
// http.DefaultTransport, because closing any httptest.Server closes the idle
// connections of that one, which can break a request of a parallel test.
var testTransport = http.DefaultTransport.(*http.Transport).Clone()

var testClient = &http.Client{Transport: testTransport}
