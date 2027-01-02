"""Exceptions for the Guino SDK."""

from __future__ import annotations


class GuinoError(Exception):
    """Base exception for all Guino SDK errors."""

    def __init__(self, message: str, status_code: int | None = None) -> None:
        self.message = message
        self.status_code = status_code
        # Names the failure, such as "not_found"; None when the server gives it no name.
        self.code: str | None = None
        # What an exec that timed out (408) had printed until then.
        self.stdout = ""
        self.stderr = ""
        self.truncated = False
        # With kill_on_timeout: whether that command was ended; else None.
        self.killed: bool | None = None
        super().__init__(message)


class NotFoundError(GuinoError):
    """Raised when a resource is not found (404)."""

    def __init__(self, message: str = "Resource not found") -> None:
        super().__init__(message, status_code=404)


class AuthenticationError(GuinoError):
    """Raised when authentication fails (401/403)."""

    def __init__(self, message: str = "Authentication failed") -> None:
        super().__init__(message, status_code=401)


class RateLimitError(GuinoError):
    """Raised when rate limit is exceeded (429)."""

    def __init__(self, message: str = "Rate limit exceeded") -> None:
        super().__init__(message, status_code=429)


class ValidationError(GuinoError):
    """Raised when the request is invalid (400)."""

    def __init__(self, message: str = "Invalid request") -> None:
        super().__init__(message, status_code=400)


# Deprecated alias retained for the 0.1.x transition.
DenError = GuinoError
