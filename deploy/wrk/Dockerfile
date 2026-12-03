FROM alpine:3.22
RUN apk add --no-cache wrk
# ENTRYPOINT нет намеренно. Нагрузка запускается командой
#   docker compose run --rm wrk wrk -t2 -c20 -d30s <url>
# и с ENTRYPOINT ["wrk"] она превратилась бы в wrk wrk -t2 ...
CMD ["wrk"]
