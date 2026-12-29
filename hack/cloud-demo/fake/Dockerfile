# The cloud demo's fake, with a cloud definition's tests. kind-up.sh builds the binary and copies the tests next to
# this file first.
FROM gcr.io/distroless/static:nonroot
COPY --chmod=0555 cloud-fake /cloud-fake
COPY --chmod=0444 tests/ /tests/
USER 65532:65532
ENTRYPOINT ["/cloud-fake", "--tests", "/tests"]
