### Fixed

- Fork releases build and publish their own GitHub binaries without attempting to push images to the upstream Docker Hub namespace or notify upstream Telegram and companion repositories. Docker and notification jobs run only in `luqman-v1/9router-go`; canonical release behavior and tag-derived prerelease classification stay unchanged.
- Fork prerelease notes direct users to the fork's binary assets instead of advertising upstream Docker images that the fork did not build.
- This is a fork-only release automation correction, not a port of gateway behavior. The workflow regression test fails on the unmodified workflow for both missing repository guards and passes with the guards present.
