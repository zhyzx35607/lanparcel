#!/usr/bin/env python3
"""Keep the original expiry smoke-check command available."""

from smoke_lanparcel_ci_recovery import main


if __name__ == "__main__":
    raise SystemExit(main())
