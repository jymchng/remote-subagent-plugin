// Two threads ping-pong over a unix socketpair (blocking read -> wake -> write), like a
// request/response over a unix socket. Records round-trip latency percentiles. No Go runtime.
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>
#include <sys/socket.h>
#include <pthread.h>
static int sv[2];
static double now(void){struct timespec t;clock_gettime(CLOCK_MONOTONIC,&t);return t.tv_sec*1e3+t.tv_nsec/1e6;}
static void*echo(void*a){char b[64];for(;;){ssize_t n=read(sv[1],b,sizeof b);if(n<=0)return 0;write(sv[1],b,n);}}
static int cmp(const void*a,const void*b){double x=*(double*)a,y=*(double*)b;return x<y?-1:x>y;}
int main(int argc,char**argv){
  int N=argc>1?atoi(argv[1]):20000; socketpair(AF_UNIX,SOCK_STREAM,0,sv);
  pthread_t th; pthread_create(&th,0,echo,0);
  double*lat=malloc(N*sizeof(double)); char b[8]="ping";
  for(int i=0;i<N;i++){double t0=now();write(sv[0],b,4);read(sv[0],b,4);lat[i]=now()-t0;}
  qsort(lat,N,sizeof(double),cmp);
  int over5=0,over50=0; for(int i=0;i<N;i++){if(lat[i]>5)over5++;if(lat[i]>50)over50++;}
  printf("n=%d p50=%.3fms p99=%.3fms p99.9=%.3fms max=%.1fms   >5ms:%d >50ms:%d\n",N,lat[N/2],lat[(int)(N*.99)],lat[(int)(N*.999)],lat[N-1],over5,over50);
  return 0;}
