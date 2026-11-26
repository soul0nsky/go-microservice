FROM alpine:3.22
RUN apk add --no-cache wrk
# No ENTRYPOINT on purpose: the load test is started as
#   docker compose run --rm wrk wrk -t12 -c500 -d60s <url>
# and with ENTRYPOINT ["wrk"] that command would turn into "wrk wrk -t12 ...".
CMD ["wrk"]
