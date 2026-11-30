FROM alpine:3.22
RUN apk add --no-cache wrk
# ENTRYPOINT нет намеренно. Нагрузка запускается командой
#   docker compose run --rm wrk wrk -t12 -c500 -d60s <url>
# и с ENTRYPOINT ["wrk"] она превратилась бы в wrk wrk -t12 ...
CMD ["wrk"]
