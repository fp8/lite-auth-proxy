@flex-only @grpc
Feature: gRPC transcoding with authentication
  With gRPC transcoding on, the proxy answers every request itself, so it must
  apply the same authentication as the plain HTTP path before calling the gRPC
  backend, and pass the caller's identity on as gRPC metadata.

  These scenarios run against dedicated proxies with authentication switched on,
  in front of the same grpc-echo backend. Its Echo method returns the identity
  it received as "userId".

  Scenario: A gRPC call without credentials is rejected
    Given the grpc-transcoding proxy with authentication is running
    When I POST JSON '{"message": "ping"}' to "/greeter.v1.Greeter/Echo"
    Then the response status should be 401
    And the response content type should be "application/problem+json"

  Scenario: A gRPC call with a wrong API key is rejected
    Given the grpc-transcoding proxy with authentication is running
    And I present an invalid API key
    When I POST JSON '{"message": "ping"}' to "/greeter.v1.Greeter/Echo"
    Then the response status should be 401
    And the response content type should be "application/problem+json"

  Scenario: A gRPC call with a malformed token is rejected
    Given the grpc-transcoding proxy with authentication is running
    And I present an invalid token
    When I POST JSON '{"message": "ping"}' to "/greeter.v1.Greeter/Echo"
    Then the response status should be 401
    And the response content type should be "application/problem+json"

  Scenario: A gRPC call with a valid API key reaches the backend with its identity
    Given the grpc-transcoding proxy with authentication is running
    And I present a valid API key
    When I POST JSON '{"message": "ping"}' to "/greeter.v1.Greeter/Echo"
    Then the response status should be 200
    And the response JSON field "message" should be "ping"
    And the response JSON field "userId" should be "e2e-service"

  @jwt
  Scenario: A gRPC call with a valid token reaches the backend with the user's identity
    Given the grpc-transcoding proxy with authentication is running
    And I present a valid token
    When I POST JSON '{"message": "ping"}' to "/greeter.v1.Greeter/Echo"
    Then the response status should be 200
    And the response JSON field "message" should be "ping"
    And the response JSON field "userId" should be the id of the logged-in user

  Scenario: A caller cannot choose the identity the backend receives
    Given the grpc-transcoding proxy with authentication is running
    And I present a valid API key
    And I set the header "X-AUTH-USER-ID" to "somebody-else"
    When I POST JSON '{"message": "ping"}' to "/greeter.v1.Greeter/Echo"
    Then the response status should be 200
    And the response JSON field "userId" should be "e2e-service"

  @jwt
  Scenario: A valid token of a user who is not on the email allowlist is rejected
    Given the grpc-transcoding proxy that only allows another user is running
    And I present a valid token
    When I POST JSON '{"message": "ping"}' to "/greeter.v1.Greeter/Echo"
    Then the response status should be 401
    And the response content type should be "application/problem+json"
