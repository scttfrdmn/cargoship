#!/bin/bash
# Prints the CargoShip tracing and metrics commands, with a short explanation of
# each. It runs no upload (that needs AWS credentials and a bucket), so nothing
# here touches S3. Run it from the repository root.
#
# The full guide: https://cargoship.app/guides/features/observability

set -euo pipefail

echo "CargoShip tracing and metrics"
echo "============================="
echo ""

# Demo 1: stdout tracing (the default exporter)
echo "1. Spans on stdout"
echo "------------------"
echo "  cargoship upload ./data s3://bucket/prefix --tracing"
echo ""
echo "Prints the spans as JSON. Their hierarchy:"
echo "  upload                  the whole run"
echo "    pipeline.<stage>      a pipeline stage, such as pipeline.scanner"
echo "    pipeline.job          one per chunk"
echo "      pipeline.retry      one per retried attempt"
echo ""

# Demo 2: Jaeger, through its OTLP gRPC receiver
echo "2. Jaeger"
echo "---------"
echo "The otlp exporter speaks OTLP over gRPC without TLS, which Jaeger receives on"
echo "port 4317. There is no separate jaeger exporter."
echo ""
echo "  docker run -d --name jaeger \\"
echo "    -e COLLECTOR_OTLP_ENABLED=true \\"
echo "    -p 16686:16686 -p 4317:4317 \\"
echo "    jaegertracing/all-in-one:latest"
echo ""
echo "  cargoship upload ./data s3://bucket/prefix \\"
echo "    --tracing --tracing-exporter otlp \\"
echo "    --tracing-endpoint localhost:4317"
echo ""
echo "Then open http://localhost:16686."
echo ""

# Demo 3: any OpenTelemetry Collector
echo "3. An OpenTelemetry Collector"
echo "-----------------------------"
echo "  cargoship upload ./data s3://bucket/prefix \\"
echo "    --tracing --tracing-exporter otlp \\"
echo "    --tracing-endpoint collector.internal:4317"
echo ""

# Demo 4: tracing and Prometheus metrics together
echo "4. Tracing and Prometheus metrics"
echo "---------------------------------"
echo "  cargoship upload ./data s3://bucket/prefix \\"
echo "    --tracing --tracing-exporter otlp \\"
echo "    --tracing-endpoint localhost:4317 \\"
echo "    --prometheus-addr localhost:9090"
echo ""
echo "Metrics are at http://localhost:9090/metrics while the upload runs. The"
echo "endpoint is unauthenticated, so it must bind a loopback address: :9090 or"
echo "0.0.0.0:9090 is refused unless you add --allow-public-observability."
echo ""

# Demo 5: sampling
echo "5. Sampling"
echo "-----------"
echo "  cargoship upload ./data s3://bucket/prefix \\"
echo "    --tracing --tracing-sample-rate 0.1"
echo ""
echo "Records 10% of traces. The default is 1.0, every trace."
echo ""

# Demo 6: off
echo "6. Off (the default)"
echo "--------------------"
echo "  cargoship upload ./data s3://bucket/prefix"
echo ""
echo "Without --tracing, no spans are recorded or exported."
echo ""
