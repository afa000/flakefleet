FROM python:3.14-slim
RUN pip install --no-cache-dir pytest==9.2.0 && useradd --create-home app
USER app
WORKDIR /home/app
COPY test_sample.py cpu_suite.py ./
CMD ["pytest", "-q", "--junitxml=/tmp/report.xml"]
