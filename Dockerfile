FROM scratch
LABEL org.opencontainers.image.source="https://github.com/wlstmd/k8s-rightsizing-recommender"
COPY rightsizing-recommender /rightsizing-recommender
ENTRYPOINT ["/rightsizing-recommender"]
