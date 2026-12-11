FROM yaw-e2e:base AS app
FROM busybox:1.37
COPY --from=app /yaw /real-yaw
COPY --chmod=755 candidate.sh /yaw
LABEL io.yaw.updater="true"
ENTRYPOINT ["/yaw"]
